package deploy

import (
	"regexp"
	"strings"
)

// allProfiles selects every service in the server-side compose file.
var allProfiles = []string{string(Blue), string(Green), "sidecars"}

// composeCmd builds `docker compose` command lines for a site. It is the only place they
// are built, so every command uses the same directory, env file and image variable (G-07).
type composeCmd struct {
	dir      string // site directory on the host
	image    string // APP_IMAGE; compose needs a value even for commands that do not use it
	profiles []string
}

func siteCompose(siteDir, image string, profiles ...string) composeCmd {
	return composeCmd{dir: siteDir, image: image, profiles: profiles}
}

// String returns the shell command running `docker compose <args>` in the site directory.
func (c composeCmd) String(args ...string) string {
	image := c.image
	if image == "" {
		image = "unused"
	}
	var b strings.Builder
	b.WriteString("cd " + quote(c.dir) + " && APP_IMAGE=" + word(image) + " docker compose --env-file shared/.env")
	for _, p := range c.profiles {
		b.WriteString(" --profile " + word(p))
	}
	for _, a := range args {
		b.WriteString(" " + word(a))
	}
	return b.String()
}

var plainWord = regexp.MustCompile(`^[A-Za-z0-9_./:=@%+-]+$`)

// word quotes s for the shell only when it needs it, keeping logged commands readable.
func word(s string) string {
	if plainWord.MatchString(s) {
		return s
	}
	return quote(s)
}
