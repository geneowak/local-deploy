package driver

import "strings"

// ParseDockerfileArgs returns the names of all ARG instructions in a Dockerfile, across all
// stages. It understands `ARG A`, `ARG A=default`, several declarations on one line, quoted
// defaults, comments and backslash line continuations.
func ParseDockerfileArgs(dockerfile string) map[string]bool {
	args := map[string]bool{}
	for _, line := range logicalLines(dockerfile) {
		line = strings.TrimSpace(line)
		fields := strings.Fields(line)
		if len(fields) < 2 || !strings.EqualFold(fields[0], "ARG") {
			continue
		}
		for _, decl := range splitDeclarations(line[len(fields[0]):]) {
			if name, _, _ := strings.Cut(decl, "="); isArgName(name) {
				args[name] = true
			}
		}
	}
	return args
}

// isArgName reports whether s is a variable name: a letter or underscore, then letters,
// digits or underscores.
func isArgName(s string) bool {
	for i, c := range s {
		letter := c == '_' || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
		if !letter && (i == 0 || c < '0' || c > '9') {
			return false
		}
	}
	return s != ""
}

// logicalLines joins backslash-continued lines and drops comment lines.
func logicalLines(src string) []string {
	var out []string
	var cur strings.Builder
	for line := range strings.Lines(strings.ReplaceAll(src, "\r\n", "\n")) {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") {
			continue
		}
		if body, ok := strings.CutSuffix(trimmed, `\`); ok {
			cur.WriteString(body)
			cur.WriteByte(' ')
			continue
		}
		cur.WriteString(trimmed)
		out = append(out, cur.String())
		cur.Reset()
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}

// splitDeclarations splits `A=1 B="x y" C` into its declarations, honouring quotes and
// stopping at an unquoted comment.
func splitDeclarations(s string) []string {
	var tokens []string
	var cur strings.Builder
	var quote byte
	flush := func() {
		if cur.Len() > 0 {
			tokens = append(tokens, cur.String())
			cur.Reset()
		}
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case quote != 0 && c == '\\' && i+1 < len(s):
			cur.WriteByte(c)
			i++
			cur.WriteByte(s[i])
		case quote != 0:
			if c == quote {
				quote = 0
			}
			cur.WriteByte(c)
		case c == '"' || c == '\'':
			quote = c
			cur.WriteByte(c)
		case c == '#':
			flush()
			return tokens
		case c == ' ' || c == '\t':
			flush()
		default:
			cur.WriteByte(c)
		}
	}
	flush()
	return tokens
}
