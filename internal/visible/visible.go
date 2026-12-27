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

// Text returns s with each hidden, blank or control character as its code, such
// as <U+001B>. Tabs, line ends and the plain space stay. Text that looks like
// such a code comes out as <U+003C>U+001B>, so a real one can be told apart.
func Text(s string) string { return show(s, true) }

// Line does the same for text that belongs on one line, such as a file name.
// Its tabs and line ends are shown too.
func Line(s string) string { return show(s, false) }

func show(s string, lines bool) string {
	var out strings.Builder

	var before rune // what a joiner would belong to

	for i, r := range s {
		_, size := utf8.DecodeRuneInString(s[i:])
		after := s[i+size:]

		switch {
		case lines && (r == '\t' || r == '\n' || r == '\r' && strings.HasPrefix(after, "\n")):
			before = 0
		case joins(before, r, after):
			before = r
		case hidden(r) || blank(r) || r == '<' && strings.HasPrefix(after, "U+"):
			fmt.Fprintf(&out, "<U+%04X>", r)

			before = 0

			continue
		case unicode.Is(unicode.Inherited, r): // an accent belongs to the letter before it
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

// blank reports whether r looks like a space and is not one, or means nothing
// outside one font.
func blank(r rune) bool {
	switch r {
	case ' ':
		return false
	case '\u2800', '\U0001d159', '\U00016fe4', '\U0001bc9d': // Braille, music, Khitan and shorthand
		return true
	}

	return unicode.In(r, unicode.Zs, unicode.Co)
}

const (
	nonJoiner = '\u200c'
	joiner    = '\u200d'
	asEmoji   = '\ufe0f'
	keycap    = "\u20e3"
	// emojiToo are the emoji that Unicode does not count as symbols.
	emojiToo = "\u203c\u2049\u2139\u2194\u25fb\u25fc\u25fd\u25fe\u2934\u2935\u3030\u303d"
	// skinTones follow a person or a hand.
	skinTones = "\U0001f3fb\U0001f3fc\U0001f3fd\U0001f3fe\U0001f3ff"
)

// joining are the scripts whose spelling needs joiners.
var joining = []*unicode.RangeTable{
	unicode.Arabic, unicode.Syriac, unicode.Mongolian, unicode.Devanagari, unicode.Bengali, unicode.Gurmukhi, unicode.Gujarati, unicode.Oriya,
	unicode.Tamil, unicode.Telugu, unicode.Kannada, unicode.Malayalam, unicode.Sinhala, unicode.Khmer, unicode.Myanmar,
}

// joins reports whether r belongs to the character before it. Elsewhere, or
// after one another, these would only hide something.
func joins(before, r rune, after string) bool {
	switch r {
	case asEmoji:
		return unicode.Is(unicode.So, before) || strings.ContainsRune(emojiToo, before) ||
			strings.ContainsRune("0123456789#*", before) && strings.HasPrefix(after, keycap)
	case joiner:
		return before == asEmoji || before >= '\u2600' && unicode.Is(unicode.So, before) || strings.ContainsRune(skinTones, before) ||
			unicode.In(before, joining...)
	case nonJoiner:
		return unicode.In(before, joining...)
	}

	return false
}
