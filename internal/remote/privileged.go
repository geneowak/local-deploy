package remote

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/geneowak/local-deploy/internal/helper"
)

// Privilege modes, selected with Options.Privilege (DEPLOY_PRIVILEGE).
const (
	// PrivilegeAuto uses the installed helper when its protocol matches, otherwise sudo.
	PrivilegeAuto = "auto"
	// PrivilegeHelper requires the installed helper, run with passwordless sudo.
	PrivilegeHelper = "helper"
	// PrivilegeSudo runs the embedded helper script through sudo, with the password if
	// one is needed.
	PrivilegeSudo = "sudo"
)

// ErrHelperUnavailable means PrivilegeHelper was asked for, but the host has no helper
// with this version's protocol.
var ErrHelperUnavailable = errors.New("the local-deploy helper is not installed on the host, or is outdated")

// Privileged runs a helper action as root and returns its stdout; stdin carries the
// action's input, if any (see the helper package). In helper mode it runs the installed
// helper with `sudo -n`; in sudo mode it passes the embedded script to `sudo sh -c`, so
// both modes run the same, validated actions.
func (c *Client) Privileged(ctx context.Context, action string, args []string, stdin []byte) (string, error) {
	useHelper, err := c.useHelper(ctx)
	if err != nil {
		return "", err
	}
	words := make([]string, 0, len(args)+1)
	for _, a := range append([]string{action}, args...) {
		words = append(words, Quote(a))
	}
	line := strings.Join(words, " ")
	if !useHelper {
		out, err := c.sudo.run(ctx, "sh -c "+Quote(helper.Script)+" helper "+line, stdin)
		if err != nil {
			return out, fmt.Errorf("%s: %w", action, err)
		}
		return out, nil
	}
	var stdout, stderr bytes.Buffer
	if err := c.RunStreaming(ctx, "sudo -n "+helper.Path+" "+line, bytes.NewReader(stdin), &stdout, &stderr); err != nil {
		return stdout.String(), fmt.Errorf("%s: %w", action, commandError(err, stdout.String(), stderr.String()))
	}
	return stdout.String(), nil
}

// PrivilegeMode reports how Privileged elevates: "helper", "sudo-nopasswd" or "sudo".
// It never asks for a password.
func (c *Client) PrivilegeMode(ctx context.Context) (string, error) {
	useHelper, err := c.useHelper(ctx)
	switch {
	case err != nil:
		return "", err
	case useHelper:
		return PrivilegeHelper, nil
	case c.sudo.passwordless(ctx):
		return "sudo-nopasswd", nil
	default:
		return PrivilegeSudo, nil
	}
}

// useHelper decides, once per connection, whether Privileged uses the installed helper.
func (c *Client) useHelper(ctx context.Context) (bool, error) {
	c.privMu.Lock()
	defer c.privMu.Unlock()
	if c.privSet {
		return c.helper, nil
	}
	if c.opts.Privilege == PrivilegeSudo {
		c.helper, c.privSet = false, true
		return false, nil
	}
	// Look for the file first: a sudo attempt that fails is logged on the host.
	out, err := c.Run(ctx, "[ -x "+helper.Path+" ] && sudo -n "+helper.Path+" "+Quote(helper.Version))
	version := strings.TrimSpace(out)
	if err == nil && version == helper.ProtocolString {
		c.helper, c.privSet = true, true
		return true, nil
	}
	if c.opts.Privilege == PrivilegeHelper {
		if err == nil {
			return false, fmt.Errorf("%w: it speaks protocol %q, this local-deploy needs %s", ErrHelperUnavailable, version, helper.ProtocolString)
		}
		return false, fmt.Errorf("%w: %v", ErrHelperUnavailable, err)
	}
	c.helper, c.privSet = false, true
	return false, nil
}
