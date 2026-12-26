package docker_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/geneowak/local-deploy/internal/docker"
)

type memImage []byte

func (m memImage) InspectSize(context.Context, string) (int64, error) { return int64(len(m)), nil }
func (m memImage) Save(context.Context, string) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(m)), nil
}

// fakeHost keeps "remote" files in memory and understands the commands transfers send.
type fakeHost struct {
	mu        sync.Mutex
	files     map[string][]byte
	loaded    []byte
	dropFirst bool // fail the first upload half way through
	cmds      []string
}

func newFakeHost() *fakeHost { return &fakeHost{files: map[string][]byte{}} }

func (h *fakeHost) Run(_ context.Context, cmd string) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.cmds = append(h.cmds, cmd)
	name := quoted(cmd)
	switch {
	case strings.HasPrefix(cmd, "stat -c %s "):
		return fmt.Sprintf("%d\n", len(h.files[name])), nil
	case strings.HasPrefix(cmd, "rm -f "):
		delete(h.files, name)
	case strings.HasPrefix(cmd, "docker load -i "):
		raw, err := gunzip(h.files[name])
		if err != nil {
			return "", err
		}
		h.loaded = raw
	}
	return "", nil
}

func (h *fakeHost) RunStreaming(_ context.Context, cmd string, stdin io.Reader, _, _ io.Writer) error {
	data, err := io.ReadAll(stdin)
	if err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.cmds = append(h.cmds, cmd)
	switch {
	case cmd == "docker load":
		raw, err := gunzip(data)
		if err != nil {
			return err
		}
		h.loaded = raw
	case strings.HasPrefix(cmd, "cat >"):
		name := quoted(cmd)
		if h.dropFirst {
			h.dropFirst = false
			h.files[name] = append(h.files[name], data[:len(data)/2]...)
			return errors.New("connection reset")
		}
		if strings.HasPrefix(cmd, "cat >> ") {
			h.files[name] = append(h.files[name], data...)
		} else {
			h.files[name] = data
		}
	}
	return nil
}

func quoted(cmd string) string {
	start := strings.IndexByte(cmd, '\'')
	if start < 0 {
		return ""
	}
	end := strings.IndexByte(cmd[start+1:], '\'')
	return cmd[start+1 : start+1+end]
}

func gunzip(b []byte) ([]byte, error) {
	r, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	return io.ReadAll(r)
}

var image = memImage(bytes.Repeat([]byte("LAYER-DATA-0123456789"), 4096))

func TestStreamImage(t *testing.T) {
	host := newFakeHost()
	var last int64
	if err := docker.StreamImage(t.Context(), image, host, "site-app:1", func(sent, _ int64) { last = sent }); err != nil {
		t.Fatalf("StreamImage: %v", err)
	}
	if !bytes.Equal(host.loaded, image) || last != int64(len(image)) {
		t.Fatalf("loaded %d bytes, progress %d, want %d", len(host.loaded), last, len(image))
	}
}

// brokenHost's `docker load` fails before reading the image, as on a full disk.
type brokenHost struct{ *fakeHost }

func (brokenHost) RunStreaming(_ context.Context, _ string, _ io.Reader, _, stderr io.Writer) error {
	_, _ = io.WriteString(stderr, "no space left on device")
	return errors.New("exit status 1")
}

func TestStreamImage_ReportsTheHostsError(t *testing.T) {
	err := docker.StreamImage(t.Context(), image, brokenHost{newFakeHost()}, "site-app:1", nil)
	if err == nil || !strings.Contains(err.Error(), "no space left on device") {
		t.Fatalf("StreamImage = %v, want the host's error", err)
	}
}

const remotePath = "/opt/deployments/site/.tmp-image.tar.gz"

func TestTransferImageFile_ResumesAfterDrop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) { // failed reconnects wait before the next one
		host := newFakeHost()
		host.dropFirst = true
		reconnects := 0
		reconnect := func(context.Context) error {
			if reconnects++; reconnects < 3 {
				return errors.New("network is unreachable")
			}
			return nil
		}
		if err := docker.TransferImageFile(t.Context(), image, host, "site-app:2", remotePath, reconnect, nil); err != nil {
			t.Fatalf("TransferImageFile: %v", err)
		}
		if !bytes.Equal(host.loaded, image) || reconnects != 3 {
			t.Fatalf("loaded %d bytes after %d reconnects", len(host.loaded), reconnects)
		}
		if !slices.ContainsFunc(host.cmds, func(c string) bool { return strings.HasPrefix(c, "cat >> ") }) {
			t.Fatalf("expected a resumed (appending) upload, commands: %q", host.cmds)
		}
		if _, ok := host.files[remotePath]; ok {
			t.Fatal("remote archive was not removed")
		}
	})
}

func TestTransferImageFile_GivesUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		host := newFakeHost()
		host.dropFirst = true
		err := docker.TransferImageFile(t.Context(), image, host, "site-app:2", remotePath,
			func(context.Context) error { return errors.New("network is unreachable") }, nil)
		if err == nil || !strings.Contains(err.Error(), "network is unreachable") || host.loaded != nil {
			t.Fatalf("TransferImageFile = %v", err)
		}
	})
}

// What a killed deploy left behind belongs to another image, whatever its size.
func TestTransferImageFile_IgnoresLeftovers(t *testing.T) {
	for _, size := range []int{5, 1 << 20} {
		host := newFakeHost()
		host.files[remotePath] = bytes.Repeat([]byte("Z"), size)
		if err := docker.TransferImageFile(t.Context(), image, host, "site-app:3", remotePath, nil, nil); err != nil {
			t.Fatalf("with a leftover of %d bytes: %v", size, err)
		}
		if !bytes.Equal(host.loaded, image) {
			t.Fatalf("with a leftover of %d bytes, the loaded image differs", size)
		}
	}
}

func TestBuildArgs(t *testing.T) {
	got := docker.BuildArgs(docker.BuildSpec{
		Dockerfile: "Dockerfile", Platform: "linux/arm64", Tag: "site-app:1",
		BuildArgs: map[string]string{"VITE_B": "2", "VITE_A": "1"},
		CacheFrom: []string{"type=gha"}, CacheTo: []string{"type=gha,mode=max"},
	})
	want := []string{"build", "--load", "--platform", "linux/arm64", "-f", "Dockerfile", "-t", "site-app:1",
		"--build-arg", "VITE_A=1", "--build-arg", "VITE_B=2", "--cache-from", "type=gha", "--cache-to", "type=gha,mode=max", "."}
	if !slices.Equal(got, want) {
		t.Fatalf("BuildArgs = %q", got)
	}
}

func TestEmulated(t *testing.T) {
	for _, tc := range []struct {
		daemon, platform string
		want             bool
	}{
		{"linux/amd64", "linux/amd64", false},
		{"linux/arm64", "linux/arm64", false},
		{"linux/amd64", "linux/arm64", true},
		{"linux/arm64", "linux/amd64", true},
		{"linux/arm", "linux/arm/v7", false},
		{"", "linux/arm64", false}, // unknown: no warning
	} {
		if got := docker.Emulated(tc.daemon, tc.platform); got != tc.want {
			t.Errorf("Emulated(%q, %q) = %v", tc.daemon, tc.platform, got)
		}
	}
}
