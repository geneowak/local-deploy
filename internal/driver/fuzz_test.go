package driver

import (
	"regexp"
	"strings"
	"testing"
)

var argName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// FuzzParseDockerfileArgs checks that the ARG parser never panics, returns only valid
// names, and always finds an ARG on its own line.
func FuzzParseDockerfileArgs(f *testing.F) {
	for _, seed := range []string{
		"FROM alpine\nARG A\n",
		"ARG A=1 B=\"two words\" \\\n    C\n",
		"arg lower=1",
		"# ARG COMMENTED\nRUN echo ARG NOT_ONE",
		"ARG\n",
		"ARG A=\"unterminated",
	} {
		f.Add(seed, "VITE_TITLE")
	}
	f.Fuzz(func(t *testing.T, dockerfile, name string) {
		for k := range ParseDockerfileArgs(dockerfile) {
			if !argName.MatchString(k) {
				t.Fatalf("parsed invalid ARG name %q from %q", k, dockerfile)
			}
		}
		if !argName.MatchString(name) {
			return
		}
		// A complete line (the preceding text cannot continue onto it) declaring name.
		withArg := strings.TrimRight(dockerfile, "\\ \t\r\n") + "\n\nARG " + name + "\n"
		if strings.HasSuffix(strings.TrimRight(dockerfile, " \t\r\n"), "\\") {
			withArg = "ARG " + name + "\n" + dockerfile
		}
		if !ParseDockerfileArgs(withArg)[name] {
			t.Fatalf("ARG %s not found in:\n%s", name, withArg)
		}
	})
}
