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

func TestTransferImageFile_ResumesAfterDrop(t *testing.T) {
	host := newFakeHost()
	host.dropFirst = true
	const remotePath = "/opt/deployments/site/.tmp-image.tar.gz"
	if err := docker.TransferImageFile(t.Context(), image, host, "site-app:2", remotePath, 3, nil); err != nil {
		t.Fatalf("TransferImageFile: %v", err)
	}
	if !bytes.Equal(host.loaded, image) {
		t.Fatal("loaded image differs from the original")
	}
	if !slices.ContainsFunc(host.cmds, func(c string) bool { return strings.HasPrefix(c, "cat >> ") }) {
		t.Fatalf("expected a resumed (appending) upload, commands: %q", host.cmds)
	}
	if _, ok := host.files[remotePath]; ok {
		t.Fatal("remote archive was not removed")
	}
}

func TestTransferImageFile_ResetsOversizedLeftover(t *testing.T) {
	host := newFakeHost()
	const remotePath = "/opt/deployments/site/.tmp-image.tar.gz"
	host.files[remotePath] = bytes.Repeat([]byte("Z"), 1<<20)
	small := memImage("small-image")
	if err := docker.TransferImageFile(t.Context(), small, host, "site-app:3", remotePath, 2, nil); err != nil {
		t.Fatalf("TransferImageFile: %v", err)
	}
	if !bytes.Equal(host.loaded, small) {
		t.Fatalf("loaded %q", host.loaded)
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
