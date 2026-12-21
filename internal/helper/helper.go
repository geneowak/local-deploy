// Package helper holds the shell script that performs local-deploy's privileged actions
// on the host: installing a site's nginx files, preparing its data paths and reading or
// deleting its certificate. See helper.sh for the actions and how they are validated.
//
// The remote package runs the script, either as the file `init` installs (helper mode)
// or through `sudo sh -c` (sudo mode); the deploy package installs it.
package helper

import (
	_ "embed"
	"strconv"
)

// Script is the helper's source.
//
//go:embed helper.sh
var Script string

// Protocol is the version the script prints for `version`. Raise it whenever an action
// or its arguments change, so clients notice an outdated installed helper.
const Protocol = 1

// ProtocolString is Protocol as `version` prints it.
var ProtocolString = strconv.Itoa(Protocol)

// Installed locations.
const (
	Path            = "/usr/local/libexec/local-deploy/helper"
	DeployPathsFile = "/etc/local-deploy/deploy-paths" // one DEPLOY_PATH per line
)

// Actions.
const (
	Version     = "version"
	NginxApply  = "nginx-apply"
	NginxRemove = "nginx-remove"
	PreparePath = "prepare-path"
	CertInfo    = "cert-info"
	CertDelete  = "cert-delete"
)
