package relay

import (
	"strings"
	"testing"
)

func TestNormalizeLabelValid(t *testing.T) {
	cases := []struct{ in, want string }{
		{"happy-hippo", "happy-hippo"},
		{"  spaced-out  ", "spaced-out"},
		{"", ""},
		{"Relay_01.tokyo", "Relay_01.tokyo"},
		{strings.Repeat("a", MaxLabelWidth), strings.Repeat("a", MaxLabelWidth)},
		{" 自由中继-01 ", "自由中继-01"},
		{"開放網路", "開放網路"},
		{"𠮷", "𠮷"},
		{strings.Repeat("中", 31) + "a", strings.Repeat("中", 31) + "a"},
	}
	for _, c := range cases {
		got, err := NormalizeLabel(c.in)
		if err != nil {
			t.Errorf("NormalizeLabel(%q) unexpected error: %v", c.in, err)
			continue
		}
		if got != c.want {
			t.Errorf("NormalizeLabel(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestNormalizeLabelRejectsUnsafe(t *testing.T) {
	cases := []string{
		"<script>alert(1)</script>",
		"has space",
		"emoji😀",
		`quote"`,
		"semi;colon",
		strings.Repeat("a", MaxLabelWidth+1),
		strings.Repeat("中", 32),
		strings.Repeat("中", 31) + "ab",
		"自由 中继",
		"自由　中继",
		"自由\n中继",
		"自由\u200b中继",
		"自由\u202e中继",
		"自由。",
		"<自由>",
		"\xe4\xb8",
		// Look-alikes: Cyrillic a, fullwidth A, compatibility 金, radical 人.
		"h\u0430ppy-hippo",
		"\uff21",
		"\uf90a",
		"\u2f08",
	}
	for _, in := range cases {
		if _, err := NormalizeLabel(in); err == nil {
			t.Errorf("NormalizeLabel(%q) expected error, got nil", in)
		}
	}
}
