package golang_test

import (
	"os/exec"
	"reflect"
	"strings"
	"testing"

	"github.com/geneowak/local-deploy/internal/driver/drivertest"
	"github.com/geneowak/local-deploy/internal/drivers/golang"
)

func TestDriver(t *testing.T) { drivertest.Run(t, &golang.Driver) }

const dockerfile = "FROM golang\nARG VERSION\nARG COMMIT_SHA\nARG BUILD_TIME\nARG BUILD_FLAVOR\n"

func TestBuildArgs_VersionAndCommit(t *testing.T) {
	// Outside a git repository the commit is "unknown", and BUILD_TIME is never invented (L-06).
	args, _, err := golang.Driver.BuildArgs(t.Context(), t.TempDir(), map[string]string{"BUILD_FLAVOR": "lite"}, nil, dockerfile)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"VERSION": "dev", "COMMIT_SHA": "unknown", "BUILD_FLAVOR": "lite"}
	if !reflect.DeepEqual(args, want) {
		t.Fatalf("BuildArgs = %v, want %v", args, want)
	}

	env := map[string]string{"VERSION": "1.4.0", "COMMIT_SHA": "deadbee", "BUILD_TIME": "2026-01-02T03:04:05Z"}
	args, _, _ = golang.Driver.BuildArgs(t.Context(), t.TempDir(), env, nil, dockerfile)
	want = map[string]string{"VERSION": "1.4.0", "COMMIT_SHA": "deadbee", "BUILD_TIME": "2026-01-02T03:04:05Z"}
	if !reflect.DeepEqual(args, want) {
		t.Fatalf("BuildArgs from env = %v, want %v", args, want)
	}

	// Undeclared ARGs are never passed.
	args, _, _ = golang.Driver.BuildArgs(t.Context(), t.TempDir(), nil, nil, "FROM golang\n")
	if len(args) != 0 {
		t.Fatalf("BuildArgs without ARGs = %v", args)
	}
}

func TestBuildArgs_CommitFromProjectRepository(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	for _, args := range [][]string{
		{"init", "-q"},
		{"-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "init"},
	} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	sha, _ := exec.Command("git", "-C", dir, "rev-parse", "--short", "HEAD").Output()
	args, _, err := golang.Driver.BuildArgs(t.Context(), dir, nil, nil, dockerfile)
	if err != nil || args["COMMIT_SHA"] != strings.TrimSpace(string(sha)) {
		t.Fatalf("COMMIT_SHA = %q, want %q (%v)", args["COMMIT_SHA"], sha, err)
	}
}
