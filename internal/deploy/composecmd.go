package deploy

import (
	"fmt"
	"regexp"
	"strings"
)

// allProfiles selects every service in the server-side compose file.
var allProfiles = []string{string(Blue), string(Green), "sidecars"}

// The live files and the staged files of a release in progress, relative to the site
// directory. A release writes only staged files and promotes them after it has committed,
// so a failed release never changes what the live containers would load.
const (
	liveComposeFile = "docker-compose.yml"
	liveEnvFile     = "shared/.env"
	// releaseComposeFile runs the release's own containers (release command, new slot,
	// new backing services) with the staged env.
	releaseComposeFile = "docker-compose.release.yml"
	stagedEnvFile      = "shared/.env.next"
	// stagedComposeFile becomes docker-compose.yml; it loads shared/.env.
	stagedComposeFile = "docker-compose.yml.next"
)

// composeCmd builds `docker compose` command lines for a site. It is the only place they
// are built, so every command uses the same directory, files and image variable.
type composeCmd struct {
	dir      string // site directory on the host
	file     string // compose file; "" means the live docker-compose.yml
	envFile  string // env file for ${VAR} interpolation
	image    string // APP_IMAGE; compose needs a value even for commands that do not use it
	profiles []string
}

// siteCompose runs compose with the site's live files.
func siteCompose(siteDir, image string, profiles ...string) composeCmd {
	return composeCmd{dir: siteDir, envFile: liveEnvFile, image: image, profiles: profiles}
}

// releaseCompose runs compose with a release's staged files.
func releaseCompose(siteDir, image string, profiles ...string) composeCmd {
	return composeCmd{dir: siteDir, file: releaseComposeFile, envFile: stagedEnvFile, image: image, profiles: profiles}
}

// String returns the shell command running `docker compose <args>` in the site directory.
func (c composeCmd) String(args ...string) string {
	image := c.image
	if image == "" {
		image = "unused"
	}
	var b strings.Builder
	b.WriteString("cd " + quote(c.dir) + " && APP_IMAGE=" + word(image) + " docker compose")
	if c.file != "" {
		b.WriteString(" -f " + word(c.file))
	}
	b.WriteString(" --env-file " + word(c.envFile))
	for _, p := range c.profiles {
		b.WriteString(" --profile " + word(p))
	}
	for _, a := range args {
		b.WriteString(" " + word(a))
	}
	return b.String()
}

// sidecarsCmd moves the sidecars to image. It names them and passes --no-deps, because a
// plain `up` also recreates every backing service whose configuration changed, which only
// --recreate-backing may do.
func sidecarsCmd(siteDir, image string, sidecars []string) string {
	args := append([]string{"up", "-d", "--no-deps"}, sidecars...)
	return siteCompose(siteDir, image, "sidecars").String(args...)
}

// removeServicesCmd stops and removes the containers of services that are no longer in the
// compose file. It finds them by label, as compose does not know them any more.
func removeServicesCmd(project string, services []string) string {
	var list []string
	for _, s := range services {
		list = append(list, fmt.Sprintf("docker ps -aq --filter label=com.docker.compose.project=%s --filter label=com.docker.compose.service=%s", word(project), word(s)))
	}
	return fmt.Sprintf(`ids=$(%s) && if [ -n "$ids" ]; then docker stop $ids && docker rm $ids; fi`, strings.Join(list, " && "))
}

var plainWord = regexp.MustCompile(`^[A-Za-z0-9_./:=@%+-]+$`)

// word quotes s for the shell only when it needs it, keeping logged commands readable.
func word(s string) string {
	if plainWord.MatchString(s) {
		return s
	}
	return quote(s)
}
