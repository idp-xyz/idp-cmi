package cmi

import "unicode"

// A rough, script-aware estimate of what a text costs the embedding server in tokens (ADR-0001 D86, D90): one token for each Han,
// kana or Hangul rune, one for each ASCII digit and each ASCII punctuation mark or symbol (digits, identifiers, JSON and code run at
// about one token per character, measured with the Qwen3 tokenizer), and one for every four bytes of the rest (letters and spaces, and
// the other scripts: English runs about 0.25 token per byte). It is meant to keep a text under a server limit with a margin, not to
// count exactly.
func isCJK(r rune) bool {
	return unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r) || unicode.Is(unicode.Hangul, r)
}

// oneToken says whether r is a token of its own; otherwise it counts by its bytes.
func oneToken(r rune) bool {
	return isCJK(r) || (r > ' ' && r < 0x7f && !unicode.IsLetter(r))
}

// EstimateTokens is the estimate for text.
func EstimateTokens(text string) int {
	whole, other := 0, 0
	for _, r := range text {
		if oneToken(r) {
			whole++
		} else {
			other += len(string(r))
		}
	}
	return whole + (other+3)/4
}

// CutToTokens returns text unchanged when its estimate is within max, and otherwise the longest prefix, ending at a rune boundary,
// whose estimate is within max.
func CutToTokens(text string, max int) string {
	if EstimateTokens(text) <= max {
		return text
	}
	whole, other := 0, 0
	for i, r := range text {
		w, o := whole, other
		if oneToken(r) {
			w++
		} else {
			o += len(string(r))
		}
		if w+(o+3)/4 > max {
			return text[:i]
		}
		whole, other = w, o
	}
	return text
}
