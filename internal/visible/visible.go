// Package visible makes characters that a terminal obeys or does not show
// readable, so that text from a client cannot hide or rewrite itself in front
// of whoever approves it.
package visible

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Text returns s with each hidden or control character as its code, such as
// <U+001B>. Tabs and line ends stay.
func Text(s string) string { return show(s, true) }

// Line does the same for text that belongs on one line, such as a file name.
// Its tabs and line ends are shown too.
func Line(s string) string { return show(s, false) }

func show(s string, lines bool) string {
	var out strings.Builder

	var before rune // the last character that was kept

	for i, r := range s {
		_, size := utf8.DecodeRuneInString(s[i:])

		switch {
		case lines && (r == '\t' || r == '\n' || r == '\r' && strings.HasPrefix(s[i+size:], "\n")):
			before = 0
		case joins(before, r):
			before = r
		case hidden(r):
			fmt.Fprintf(&out, "<U+%04X>", r)

			before = 0

			continue
		default:
			before = r
		}

		out.WriteRune(r)
	}

	return out.String()
}

// hidden reports whether r moves the cursor, turns text around or takes no
// space of its own.
func hidden(r rune) bool {
	return unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp,
		unicode.Other_Default_Ignorable_Code_Point, unicode.Variation_Selector) &&
		!unicode.Is(unicode.Prepended_Concatenation_Mark, r) // Arabic signs that do show
}

const (
	nonJoiner = '\u200c'
	joiner    = '\u200d'
	asEmoji   = '\ufe0f'
)

// joins reports whether r belongs to the character before it. Persian, the
// scripts of India and emoji need these. After a letter that English code
// could use, or after one another, they would only hide something.
func joins(before, r rune) bool {
	switch r {
	case asEmoji:
		return before > unicode.MaxASCII && unicode.Is(unicode.So, before)
	case joiner:
		return before == asEmoji || before > unicode.MaxASCII && (unicode.In(before, unicode.So, unicode.Sk) || ownScript(before))
	case nonJoiner:
		return ownScript(before)
	}

	return false
}

// ownScript reports whether r is a letter, or a mark on one, that does not
// look like a Latin letter.
func ownScript(r rune) bool {
	return unicode.In(r, unicode.L, unicode.M) && !hidden(r) &&
		!unicode.In(r, unicode.Latin, unicode.Greek, unicode.Cyrillic, unicode.Inherited, unicode.Common)
}
