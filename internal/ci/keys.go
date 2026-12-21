// Package ci is the CI side of local-deploy (PLAN-V2 §8.5): deploy keys restricted to one
// site, the secrets a pipeline needs, and the workflow files that use them. It does not
// connect anywhere: callers read and write the server's authorized_keys and run gh or glab.
package ci

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"fmt"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
)

// commentPrefix starts the comment of every CI key: local-deploy-ci:<domain>:<yyyy-mm-dd>.
const commentPrefix = "local-deploy-ci:"

// Key is a CI deploy key in authorized_keys.
type Key struct {
	Domain      string `json:"domain"`
	Date        string `json:"date"` // yyyy-mm-dd, when it was created
	Fingerprint string `json:"fingerprint"`
	Options     string `json:"options"`
}

// NewKey generates an ed25519 key for domain. It returns the private key in OpenSSH format
// and its authorized_keys line. The line restricts the key to commands and to tunnels to the
// site's health ports on 127.0.0.1: no PTY, agent or X11 forwarding, and no other tunnels.
func NewKey(domain string, created time.Time, ports ...int) (privatePEM []byte, line string, err error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, "", err
	}
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		return nil, "", err
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		return nil, "", err
	}
	opts := []string{"restrict", "port-forwarding"}
	for _, p := range ports {
		opts = append(opts, fmt.Sprintf(`permitopen="127.0.0.1:%d"`, p))
	}
	key := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub)))
	line = strings.Join(opts, ",") + " " + key + " " + comment(domain, created.UTC().Format(time.DateOnly))
	return pem.EncodeToMemory(block), line, nil
}

func comment(domain, date string) string { return commentPrefix + domain + ":" + date }

// Installed returns the CI keys of domain in the authorized_keys content.
func Installed(authorizedKeys []byte, domain string) []Key {
	var keys []Key
	for _, line := range bytes.Split(authorizedKeys, []byte("\n")) {
		if k, ok := parse(line, domain); ok {
			keys = append(keys, k)
		}
	}
	return keys
}

// Remove returns the authorized_keys content without the CI keys of domain that match
// selects, and the keys it removed. Every other line stays as it is.
func Remove(authorizedKeys []byte, domain string, selects func(Key) bool) (rest []byte, removed []Key) {
	var kept [][]byte
	for _, line := range bytes.SplitAfter(authorizedKeys, []byte("\n")) {
		if k, ok := parse(line, domain); ok && selects(k) {
			removed = append(removed, k)
			continue
		}
		kept = append(kept, line)
	}
	return bytes.Join(kept, nil), removed
}

// parse returns the CI key of domain on line, if it is one.
func parse(line []byte, domain string) (Key, bool) {
	pub, cmt, opts, _, err := ssh.ParseAuthorizedKey(line)
	if err != nil {
		return Key{}, false
	}
	date, ok := strings.CutPrefix(cmt, commentPrefix+domain+":")
	if !ok || strings.Contains(date, ":") {
		return Key{}, false
	}
	return Key{Domain: domain, Date: date, Fingerprint: ssh.FingerprintSHA256(pub), Options: strings.Join(opts, ",")}, true
}
