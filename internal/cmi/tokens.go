package cmi

import "unicode"

// A rough, script-aware estimate of what a text costs the embedding server in tokens (ADR-0001 D86): one token for each Han, kana or
// Hangul rune, and one for every four bytes of anything else (English runs about 0.25 token per byte, a word of five letters being one
// or two). It is meant to keep a text under a server limit with a margin, not to count exactly.
func isCJK(r rune) bool {
	return unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r) || unicode.Is(unicode.Hangul, r)
}

// EstimateTokens is the estimate for text.
func EstimateTokens(text string) int {
	cjk, other := 0, 0
	for _, r := range text {
		if isCJK(r) {
			cjk++
		} else {
			other += len(string(r))
		}
	}
	return cjk + (other+3)/4
}

// CutToTokens returns text unchanged when its estimate is within max, and otherwise the longest prefix, ending at a rune boundary,
// whose estimate is within max.
func CutToTokens(text string, max int) string {
	if EstimateTokens(text) <= max {
		return text
	}
	cjk, other := 0, 0
	for i, r := range text {
		c, o := cjk, other
		if isCJK(r) {
			c++
		} else {
			o += len(string(r))
		}
		if c+(o+3)/4 > max {
			return text[:i]
		}
		cjk, other = c, o
	}
	return text
}
