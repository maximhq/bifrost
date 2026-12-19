//go:build !tinygo && !wasm

package quickjs

import "testing"

// TestCodeOnlyBlanksTextAndKeepsCode checks that codeOnly blanks string, template and comment
// text, keeps code, template substitutions, line breaks and the length of the source.
func TestCodeOnlyBlanksTextAndKeepsCode(t *testing.T) {
	for _, tc := range []struct{ source, want string }{
		{`const a = "import x"; f(a)`, `const a = "        "; f(a)`},
		{"x // import y\nz", "x            \nz"},
		{"a /* def f(): */ b", "a                b"},
		{"q = `None ${v.True} end`", "q = `     ${v.True}    `"},
		{"s = 'a\\'b' + c", "s = '    ' + c"},
		{"/* open\ncomment", "       \n       "},
		{"m = `${ {k: 1}.k } x`", "m = `${ {k: 1}.k }  `"},
		// Strings, templates and comments inside a substitution are text too; its code stays.
		{"s = `${\"None\"}`", "s = `${\"    \"}`"},
		{"s = `${await x} ${'}'} end`", "s = `${await x} ${' '}    `"},
		{"s = `a ${`b ${c} d`} e`", "s = `  ${`  ${c}  `}  `"},
		{"s = `${f(/* None */ 1)}`", "s = `${f(           1)}`"},
		// Every JavaScript line terminator ends a line comment and is kept where text is blanked.
		{"x // note\rf()", "x        \rf()"},
		{"x // note\u2028f()", "x        \u2028f()"},
		{"x // note\u2029f()", "x        \u2029f()"},
		{"x // note\r\nf()", "x        \r\nf()"},
		{"/* a\rb\u2028c\u2029d\r\n */f()", "    \r \u2028 \u2029 \r\n   f()"},
		{"q = `a\rb\u2028c`", "q = ` \r \u2028 `"},
	} {
		got := codeOnly(tc.source)
		if got != tc.want {
			t.Errorf("codeOnly(%q) = %q, want %q", tc.source, got, tc.want)
		}
		if len(got) != len(tc.source) {
			t.Errorf("codeOnly(%q) changed the length", tc.source)
		}
	}
	for _, c := range []byte("_$09azAZ") {
		if !isIdentifierByte(c) {
			t.Errorf("isIdentifierByte(%q) = false", c)
		}
	}
	for _, c := range []byte(" .-(\"") {
		if isIdentifierByte(c) {
			t.Errorf("isIdentifierByte(%q) = true", c)
		}
	}
}
