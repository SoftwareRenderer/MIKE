package exec

import "testing"

// TestNormalizePhrase covers the comparison key behind phrase-loop detection. Everything
// here is a detection miss if it goes wrong: case and run-of-whitespace differences must
// collapse (so the same sentence typed twice matches), UTF-8 must survive untouched, and
// trailing punctuation must drop without eating the word it follows — or "hello world!!!"
// stops matching "hello world".
func TestNormalizePhrase(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   string
		want string
	}{
		{name: "collapses case and whitespace", in: "  Hello   World  ", want: "hello world"},
		{name: "preserves UTF-8", in: "  Café Résumé  ", want: "café résumé"},
		{name: "punctuation only", in: "....", want: ""},
		{name: "strips trailing punctuation", in: "hello world!!!", want: "hello world"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := normalizePhrase(tc.in); got != tc.want {
				t.Errorf("normalizePhrase(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestSplitSentences covers the sentence splitter that feeds phrase detection. Exact
// segment lists are asserted wherever the boundaries are defined, because a segment that
// loses or gains a character corrupts the phrase comparison downstream. The UTF-8 rows are
// the point of the table: splitSentences walks bytes, so a boundary scan that lands
// mid-rune silently corrupts the text it is supposed to be only cutting.
func TestSplitSentences(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   string
		// want is the exact segment list; nil means only min is asserted.
		want []string
		min  int
	}{
		{
			name: "punctuation boundaries",
			in:   "Hello world. How are you? I am fine!",
			want: []string{"Hello world.", "How are you?", "I am fine!"},
		},
		{name: "no boundary", in: "No sentence boundary here at all", want: []string{"No sentence boundary here at all"}},
		{
			name: "paragraph break",
			in:   "First paragraph here is long enough.\n\nSecond paragraph also long enough.",
			min:  2,
		},
		{
			name: "multi-byte Latin",
			in:   "Café résumé naïve. Hello world!",
			want: []string{"Café résumé naïve.", "Hello world!"},
		},
		{
			// isSentenceEnd only knows ASCII .!?, so this pins that CJK passes through intact.
			name: "CJK is not corrupted",
			in:   "你好世界. 这是一个测试!",
			want: []string{"你好世界.", "这是一个测试!"},
		},
		{
			name: "4-byte emoji",
			in:   "Hello 👋 world. How are you?",
			want: []string{"Hello 👋 world.", "How are you?"},
		},
		{
			name: "mixed 2-, 3- and 4-byte runes",
			in:   "café 日本語 🎉 done. Next!",
			want: []string{"café 日本語 🎉 done.", "Next!"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := splitSentences(tc.in)

			if tc.want == nil {
				if len(got) < tc.min {
					t.Fatalf("expected at least %d segments, got %d: %v", tc.min, len(got), got)
				}
				return
			}
			if len(got) != len(tc.want) {
				t.Fatalf("segments = %v (%d), want %v (%d)", got, len(got), tc.want, len(tc.want))
			}
			for i, want := range tc.want {
				if got[i] != want {
					t.Errorf("segment %d = %q, want %q", i, got[i], want)
				}
			}
		})
	}
}
