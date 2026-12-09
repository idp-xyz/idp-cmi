package cmi

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestEstimateTokensCountsCJKByRuneAndOtherTextByFourBytes(t *testing.T) {
	for _, c := range []struct {
		text string
		want int
	}{
		{"", 0},
		{"记忆", 2},
		{"こんにちは", 5},
		{"한국어", 3},
		{"abcd", 1},
		{"abcde", 2},
		{"记忆 abcd", 2 + 1 + 1}, // the space and "abcd" are 5 bytes: ceil(5/4) = 2
	} {
		if got := EstimateTokens(c.text); got != c.want {
			t.Errorf("%q: %d, want %d", c.text, got, c.want)
		}
	}
}

func TestCutToTokensCutsAtARuneBoundaryAndOnlyWhenOver(t *testing.T) {
	zh := strings.Repeat("记", 3000)
	cut := CutToTokens(zh, 1800)
	if EstimateTokens(cut) > 1800 || EstimateTokens(cut) < 1799 || !utf8.ValidString(cut) {
		t.Fatalf("%d tokens, valid %v", EstimateTokens(cut), utf8.ValidString(cut))
	}
	en := strings.Repeat("abcdefg ", 750) // 6000 characters
	if CutToTokens(en, 1800) != en {
		t.Fatal("an English text of about 1500 tokens was cut")
	}
	long := strings.Repeat("abcdefgh", 2000) // 4000 tokens
	if got := CutToTokens(long, 1800); EstimateTokens(got) > 1800 || len(got) < 7000 {
		t.Fatalf("%d bytes, %d tokens", len(got), EstimateTokens(got))
	}
	mixed := strings.Repeat("记a", 2000)
	if got := CutToTokens(mixed, 100); EstimateTokens(got) > 100 || !utf8.ValidString(got) {
		t.Fatalf("%d tokens", EstimateTokens(got))
	}
}
