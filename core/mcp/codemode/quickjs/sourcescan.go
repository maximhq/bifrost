//go:build !tinygo && !wasm

package quickjs

import "strings"

// codeOnly returns source with the contents of its string literals, template literals and
// comments blanked to spaces, line breaks kept, so a scan reads only code: a template literal's
// ${...} substitutions are code and stay, with their own strings, templates and comments blanked
// the same way. It is a scan, not a parse: a regular expression literal counts as code.
func codeOnly(source string) string {
	out := []byte(source)
	scanCode(source, out, 0, false)
	return string(out)
}

// blankRange blanks out[from:to] to spaces, keeping every JavaScript line terminator (LF, CR,
// U+2028, U+2029) as it was.
func blankRange(out []byte, from, to int) {
	for j := from; j < to && j < len(out); j++ {
		if n := lineTerminatorAt(out, j); n > 0 {
			j += n - 1
			continue
		}
		out[j] = ' '
	}
}

// lineTerminatorAt returns the byte length of the JavaScript line terminator at b[i], 0 if none.
func lineTerminatorAt(b []byte, i int) int {
	switch {
	case b[i] == '\n' || b[i] == '\r':
		return 1
	case b[i] == 0xE2 && i+2 < len(b) && b[i+1] == 0x80 && (b[i+2] == 0xA8 || b[i+2] == 0xA9):
		return 3
	}
	return 0
}

// scanCode blanks the strings, templates and comments of source from i on, read as code, and
// returns where it stopped: the end of source, or, inside a template substitution, the index of
// the brace that closes it.
func scanCode(source string, out []byte, i int, inSubstitution bool) int {
	depth := 0
	for ; i < len(source); i++ {
		switch c := source[i]; {
		case c == '/' && i+1 < len(source) && source[i+1] == '/':
			end := strings.IndexFunc(source[i:], func(r rune) bool { return r == '\n' || r == '\r' || r == '\u2028' || r == '\u2029' })
			if end < 0 {
				end = len(source) - i
			}
			blankRange(out, i, i+end)
			i += end - 1
		case c == '/' && i+1 < len(source) && source[i+1] == '*':
			end := strings.Index(source[i+2:], "*/")
			if end < 0 {
				blankRange(out, i, len(source))
				return len(source)
			}
			blankRange(out, i, i+end+4)
			i += end + 3
		case c == '"' || c == '\'':
			start := i
			for i++; i < len(source) && source[i] != c; i++ {
				if source[i] == '\\' {
					i++
				}
			}
			blankRange(out, start+1, i)
		case c == '`':
			i = scanTemplate(source, out, i)
		case inSubstitution && c == '{':
			depth++
		case inSubstitution && c == '}':
			if depth == 0 {
				return i
			}
			depth--
		}
	}
	return i
}

// scanTemplate blanks the text of the template literal whose backtick is at i, scanning each
// ${...} substitution as code, and returns the index of its closing backtick (or the end).
func scanTemplate(source string, out []byte, i int) int {
	textStart := i + 1
	for i++; i < len(source) && source[i] != '`'; i++ {
		switch {
		case source[i] == '\\':
			i++
		case source[i] == '$' && i+1 < len(source) && source[i+1] == '{':
			blankRange(out, textStart, i)
			i = scanCode(source, out, i+2, true)
			textStart = i + 1
		}
	}
	blankRange(out, textStart, i)
	return i
}

// isIdentifierByte reports whether c can be part of an ASCII identifier.
func isIdentifierByte(c byte) bool {
	return c == '_' || c == '$' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}
