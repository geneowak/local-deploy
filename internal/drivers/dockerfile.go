package drivers

import (
	"fmt"
	"sort"
	"strings"
)

// ParseDockerfileARGs extracts all ARG names declared across any stage in a Dockerfile.
// Supports `ARG FOO`, `ARG FOO=default`, `ARG FOO="bar" BAZ=qux`, and line continuations.
func ParseDockerfileARGs(dockerfileContent string) map[string]bool {
	args := make(map[string]bool)
	lines := joinContinuedLines(dockerfileContent)

	for _, rawLine := range lines {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 || !strings.EqualFold(fields[0], "ARG") {
			continue
		}
		rest := strings.TrimSpace(line[len(fields[0]):])
		for _, token := range splitARGDeclarations(rest) {
			name := token
			if eq := strings.IndexByte(token, '='); eq != -1 {
				name = token[:eq]
			}
			name = strings.TrimSpace(name)
			if name != "" {
				args[name] = true
			}
		}
	}
	return args
}

// CollectPrefixedBuildArgs gathers all keys matching any prefix (plus explicit extraBuildArgs)
// and verifies that every collected key has a matching `ARG <KEY>` declaration in the Dockerfile.
func CollectPrefixedBuildArgs(
	appEnv map[string]string,
	prefixes []string,
	extraBuildArgs []string,
	dockerfileContent string,
) (map[string]string, error) {
	declaredARGs := ParseDockerfileARGs(dockerfileContent)
	collected := make(map[string]string)

	for k, v := range appEnv {
		for _, p := range prefixes {
			if strings.HasPrefix(k, p) {
				collected[k] = v
				break
			}
		}
	}

	var missingEnv []string
	for _, extra := range extraBuildArgs {
		val, ok := appEnv[extra]
		if !ok {
			missingEnv = append(missingEnv, extra)
			continue
		}
		collected[extra] = val
	}
	if len(missingEnv) > 0 {
		sort.Strings(missingEnv)
		return nil, fmt.Errorf(
			"DEPLOY_BUILD_ARGS references variable(s) not defined in env file: %s",
			strings.Join(missingEnv, ", "),
		)
	}

	var missingARGs []string
	for k := range collected {
		if !declaredARGs[k] {
			missingARGs = append(missingARGs, k)
		}
	}
	if len(missingARGs) > 0 {
		sort.Strings(missingARGs)
		return nil, fmt.Errorf(
			"build-time variable(s) [%s] are set in env file but missing `ARG` declarations in Dockerfile (they would be silently ignored at build time)",
			strings.Join(missingARGs, ", "),
		)
	}

	return collected, nil
}

func joinContinuedLines(src string) []string {
	rawLines := strings.Split(strings.ReplaceAll(src, "\r\n", "\n"), "\n")
	var out []string
	var buf strings.Builder

	for _, line := range rawLines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.HasSuffix(trimmed, `\`) {
			buf.WriteString(strings.TrimSuffix(trimmed, `\`))
			buf.WriteByte(' ')
			continue
		}
		if buf.Len() > 0 {
			buf.WriteString(trimmed)
			out = append(out, buf.String())
			buf.Reset()
		} else {
			out = append(out, line)
		}
	}
	if buf.Len() > 0 {
		out = append(out, buf.String())
	}
	return out
}

func splitARGDeclarations(rest string) []string {
	var tokens []string
	var cur strings.Builder
	var quote byte

	for i := 0; i < len(rest); i++ {
		c := rest[i]
		if quote != 0 {
			if c == '\\' && i+1 < len(rest) {
				cur.WriteByte(c)
				i++
				cur.WriteByte(rest[i])
				continue
			}
			if c == quote {
				quote = 0
			}
			cur.WriteByte(c)
			continue
		}
		if c == '"' || c == '\'' {
			quote = c
			cur.WriteByte(c)
			continue
		}
		if c == '#' {
			break
		}
		if c == ' ' || c == '\t' {
			if cur.Len() > 0 {
				tokens = append(tokens, cur.String())
				cur.Reset()
			}
			continue
		}
		cur.WriteByte(c)
	}
	if cur.Len() > 0 {
		tokens = append(tokens, cur.String())
	}
	return tokens
}
