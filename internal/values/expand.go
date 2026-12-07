package values

import (
	"bytes"
	"fmt"
	"regexp"
	"strings"
	"unicode"
)

// Reference is a $NAME or ${NAME} in an env file value that the parser
// replaced with nothing because no key named NAME is defined above it in
// the same file. The process environment is never consulted, so "$HOME"
// is one too. It is almost always part of a secret that happens to contain
// a dollar sign, and the value deployed is shorter than the one written.
type Reference struct {
	Key  string
	Name string
	Line int
}

// unresolvedReferences finds the references godotenv (v1.5.1) expands to
// an empty string in src. It walks the file with godotenv's own grammar:
// unquoted and double-quoted values expand $NAME and ${NAME} where NAME is
// [A-Z0-9_]+, against the keys assigned earlier in the file; single-quoted
// values and \$ stay literal. TestParseExpandsLikeGodotenv pins that
// grammar to the library, so an upgrade that changes it fails there.
func unresolvedReferences(src []byte) []Reference {
	src = bytes.ReplaceAll(src, []byte("\r\n"), []byte("\n"))
	defined := map[string]bool{}
	var found []Reference
	rest := src
	for {
		rest = statementStart(rest)
		if rest == nil {
			return found
		}
		line := bytes.Count(src[:len(src)-len(rest)], []byte("\n")) + 1
		key, after, ok := keyName(rest)
		if !ok {
			return found
		}
		expanded, next, ok := valueText(after)
		if !ok {
			return found
		}
		if expanded != "" {
			for _, name := range referencedNames(expanded) {
				if !defined[name] {
					found = append(found, Reference{Key: key, Name: name, Line: line})
				}
			}
		}
		defined[key] = true
		rest = next
	}
}

// statementStart skips whitespace and comment lines, as godotenv's
// getStatementStart does.
func statementStart(src []byte) []byte {
	for {
		position := bytes.IndexFunc(src, func(r rune) bool { return !unicode.IsSpace(r) })
		if position == -1 {
			return nil
		}
		src = src[position:]
		if src[0] != '#' {
			return src
		}
		position = bytes.IndexByte(src, '\n')
		if position == -1 {
			return nil
		}
		src = src[position:]
	}
}

// keyName reads a key up to its = or :, as godotenv's locateKeyName does.
func keyName(src []byte) (string, []byte, bool) {
	src = bytes.TrimLeftFunc(src, dotenvSpace)
	if trimmed, found := bytes.CutPrefix(src, []byte("export")); found && bytes.IndexFunc(trimmed, dotenvSpace) == 0 {
		src = bytes.TrimLeftFunc(trimmed, dotenvSpace)
	}
	for i, char := range src {
		if char == '=' || char == ':' {
			key := strings.TrimRightFunc(string(src[:i]), unicode.IsSpace)
			return key, bytes.TrimLeftFunc(src[i+1:], dotenvSpace), true
		}
	}
	return "", nil, false
}

// valueText returns the text of the value at the start of src that
// godotenv runs its variable expansion over ("" when it expands nothing:
// a single-quoted value) and the rest of the file after it.
func valueText(src []byte) (string, []byte, bool) {
	if len(src) == 0 || (src[0] != '"' && src[0] != '\'') {
		end := bytes.IndexFunc(src, func(r rune) bool { return r == '\n' || r == '\r' })
		if end == -1 {
			end = len(src)
		}
		line := []rune(string(src[:end]))
		stop := len(line)
		for i := len(line) - 1; i > 0; i-- {
			if line[i] == '#' && dotenvSpace(line[i-1]) {
				stop = i
				break
			}
		}
		return strings.TrimFunc(string(line[:stop]), dotenvSpace), src[end:], true
	}
	quote := src[0]
	for i := 1; i < len(src); i++ {
		if src[i] != quote || src[i-1] == '\\' {
			continue
		}
		if quote == '\'' {
			return "", src[i+1:], true
		}
		trim := func(r rune) bool { return r == '"' }
		value := string(bytes.TrimLeftFunc(bytes.TrimRightFunc(src[:i], trim), trim))
		return dotenvEscapes(value), src[i+1:], true
	}
	return "", nil, false
}

var (
	dotenvEscape   = regexp.MustCompile(`\\.`)
	dotenvUnescape = regexp.MustCompile(`\\([^$])`)
	dotenvVariable = regexp.MustCompile(`(\\)?(\$)(\()?\{?([A-Z0-9_]+)?\}?`)
)

// dotenvEscapes applies godotenv's escape handling for double-quoted
// values, which runs before expansion and decides which \$ survive.
func dotenvEscapes(value string) string {
	value = dotenvEscape.ReplaceAllStringFunc(value, func(match string) string {
		switch match {
		case `\n`:
			return "\n"
		case `\r`:
			return "\r"
		}
		return match
	})
	return dotenvUnescape.ReplaceAllString(value, "$1")
}

// referencedNames lists the names godotenv's expandVariables substitutes
// in text; an escaped \$ is literal.
func referencedNames(text string) []string {
	var names []string
	for _, match := range dotenvVariable.FindAllStringSubmatch(text, -1) {
		if match[1] == `\` || match[4] == "" {
			continue
		}
		names = append(names, match[4])
	}
	return names
}

func dotenvSpace(r rune) bool {
	switch r {
	case '\t', '\v', '\f', '\r', ' ', 0x85, 0xA0:
		return true
	}
	return false
}

// Warnings describes the file's unresolved references, one line per key,
// with how to keep the dollar sign.
func (f *File) Warnings() []string {
	var warnings []string
	for i := 0; i < len(f.Unresolved); {
		reference := f.Unresolved[i]
		var names []string
		for ; i < len(f.Unresolved) && f.Unresolved[i].Key == reference.Key && f.Unresolved[i].Line == reference.Line; i++ {
			names = append(names, "$"+f.Unresolved[i].Name)
		}
		subject := names[0] + " is not a key defined above it, so it was replaced with nothing"
		if len(names) > 1 {
			subject = strings.Join(names, ", ") + " are not keys defined above it, so they were replaced with nothing"
		}
		warnings = append(warnings, fmt.Sprintf("%s (line %d): %s; single-quote the value or write \\$ to keep a literal dollar sign",
			reference.Key, reference.Line, subject))
	}
	return warnings
}
