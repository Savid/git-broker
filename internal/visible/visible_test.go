package visible_test

import (
	"testing"

	"github.com/savid/git-broker/internal/visible"
)

func TestText(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct{ in, text, line string }{
		"plain":                   {"a b", "a b", "a b"},
		"tab and line end":        {"\ta\n", "\ta\n", "<U+0009>a<U+000A>"},
		"Windows line end":        {"a\r\nb", "a\r\nb", "a<U+000D><U+000A>b"},
		"back to the start":       {"evil\rgood", "evil<U+000D>good", "evil<U+000D>good"},
		"at the very end":         {"evil\r", "evil<U+000D>", "evil<U+000D>"},
		"twice before a line":     {"a\r\r\n", "a<U+000D>\r\n", "a<U+000D><U+000D><U+000A>"},
		"up and erase":            {"evil\n\x1b[1A\x1b[2Kgood", "evil\n<U+001B>[1A<U+001B>[2Kgood", "evil<U+000A><U+001B>[1A<U+001B>[2Kgood"},
		"the one-character CSI":   {"\u009b2K", "<U+009B>2K", "<U+009B>2K"},
		"backspace, bell, NUL":    {"a\b\a\x00\x7f", "a<U+0008><U+0007><U+0000><U+007F>", "a<U+0008><U+0007><U+0000><U+007F>"},
		"other line ends":         {"a\v\f\u0085\u2028\u2029", "a<U+000B><U+000C><U+0085><U+2028><U+2029>", "a<U+000B><U+000C><U+0085><U+2028><U+2029>"},
		"right to left":           {"a\u202eb\u2066c\u200f", "a<U+202E>b<U+2066>c<U+200F>", "a<U+202E>b<U+2066>c<U+200F>"},
		"no width":                {"ad\u200bm\u200di\u200cn\ufeff\u00ad\u2060", "ad<U+200B>m<U+200D>i<U+200C>n<U+FEFF><U+00AD><U+2060>", "ad<U+200B>m<U+200D>i<U+200C>n<U+FEFF><U+00AD><U+2060>"},
		"blank letters":           {"a\u3164\u115f\u034f", "a<U+3164><U+115F><U+034F>", "a<U+3164><U+115F><U+034F>"},
		"a message in tags":       {"a\U000e0041\U000e0100\ufe0f", "a<U+E0041><U+E0100><U+FE0F>", "a<U+E0041><U+E0100><U+FE0F>"},
		"joiners after accents":   {"é\u200cа\u200d", "é<U+200C>а<U+200D>", "é<U+200C>а<U+200D>"},
		"many joiners":            {"ی\u200c\u200c\u200d", "ی\u200c<U+200C><U+200D>", "ی\u200c<U+200C><U+200D>"},
		"Persian":                 {"می\u200cخواهم", "می\u200cخواهم", "می\u200cخواهم"},
		"Hindi and Chinese":       {"क्\u200dष 你好", "क्\u200dष 你好", "क्\u200dष 你好"},
		"accents":                 {"Zürich, cafe\u0301", "Zürich, cafe\u0301", "Zürich, cafe\u0301"},
		"emoji":                   {"❤\ufe0f\u200d🔥 👩🏽\u200d💻", "❤\ufe0f\u200d🔥 👩🏽\u200d💻", "❤\ufe0f\u200d🔥 👩🏽\u200d💻"},
		"spaces that are not":     {"a\u00a0b\u3000\u2003c", "a<U+00A0>b<U+3000><U+2003>c", "a<U+00A0>b<U+3000><U+2003>c"},
		"blank, or nobody knows":  {"a\u2800\U0001d159\U00016fe4\U0001bc9d\ue000", "a<U+2800><U+1D159><U+16FE4><U+1BC9D><U+E000>", "a<U+2800><U+1D159><U+16FE4><U+1BC9D><U+E000>"},
		"joiners after others":    {"密\u200c한\u200dα\u200cա\u200d®\u200d´\u200d", "密<U+200C>한<U+200D>α<U+200C>ա<U+200D>®<U+200D>´<U+200D>", "密<U+200C>한<U+200D>α<U+200C>ա<U+200D>®<U+200D>´<U+200D>"},
		"a joiner after a code":   {"\u2800\ufe0f\u200d", "<U+2800><U+FE0F><U+200D>", "<U+2800><U+FE0F><U+200D>"},
		"not a keycap":            {"1\ufe0f2 a\ufe0f", "1<U+FE0F>2 a<U+FE0F>", "1<U+FE0F>2 a<U+FE0F>"},
		"an accent hides nobody":  {"e\u0301\u200d", "e\u0301<U+200D>", "e\u0301<U+200D>"},
		"an accent in Arabic":     {"م\u064e\u200cخ", "م\u064e\u200cخ", "م\u064e\u200cخ"},
		"emoji that are not So":   {"1\ufe0f\u20e3 #\ufe0f\u20e3 ℹ\ufe0f ↔\ufe0f ‼\ufe0f ⁉\ufe0f ◾\ufe0f ⤴\ufe0f 〰\ufe0f", "1\ufe0f\u20e3 #\ufe0f\u20e3 ℹ\ufe0f ↔\ufe0f ‼\ufe0f ⁉\ufe0f ◾\ufe0f ⤴\ufe0f 〰\ufe0f", "1\ufe0f\u20e3 #\ufe0f\u20e3 ℹ\ufe0f ↔\ufe0f ‼\ufe0f ⁉\ufe0f ◾\ufe0f ⤴\ufe0f 〰\ufe0f"},
		"a typed code":            {"<U+202E> < U+1 <u>", "<U+003C>U+202E> < U+1 <u>", "<U+003C>U+202E> < U+1 <u>"},
		"bytes that are not text": {"a\xffb", "a\ufffdb", "a\ufffdb"},
	} {
		if got := visible.Text(tc.in); got != tc.text {
			t.Errorf("%s: Text(%q) = %q, want %q", name, tc.in, got, tc.text)
		}

		if got := visible.Line(tc.in); got != tc.line {
			t.Errorf("%s: Line(%q) = %q, want %q", name, tc.in, got, tc.line)
		}
	}
}
