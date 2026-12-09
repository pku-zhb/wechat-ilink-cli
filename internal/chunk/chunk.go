package chunk

import (
	"strings"
	"unicode/utf8"
)

const DefaultMaxBytes = 3800

// SplitUTF8 splits text into chunks of at most maxBytes UTF-8 bytes without
// breaking multi-byte runes, preferring paragraph, newline, sentence, or space
// boundaries when possible.
func SplitUTF8(text string, maxBytes int) []string {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBytes
	}
	if len(text) <= maxBytes {
		return []string{text}
	}

	var out []string
	rem := text
	for len(rem) > 0 {
		if len(rem) <= maxBytes {
			if trimmed := strings.TrimSpace(rem); trimmed != "" {
				out = append(out, trimmed)
			}
			break
		}
		prefix := utf8Prefix(rem, maxBytes)
		cut := chooseBreakIndex(prefix)
		part := strings.TrimSpace(rem[:cut])
		if part != "" {
			out = append(out, part)
		}
		rem = strings.TrimLeft(rem[cut:], " \t\r\n")
	}
	return out
}

func utf8Prefix(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	idx := 0
	for idx < len(s) {
		_, size := utf8.DecodeRuneInString(s[idx:])
		if idx+size > maxBytes {
			break
		}
		idx += size
	}
	if idx == 0 {
		// Defensive fallback for invalid UTF-8 single byte.
		return s[:1]
	}
	return s[:idx]
}

func chooseBreakIndex(prefix string) int {
	minIdx := len(prefix) / 2
	if idx := strings.LastIndex(prefix, "\n\n"); idx >= minIdx {
		return idx + 2
	}
	if idx := strings.LastIndex(prefix, "\n"); idx >= minIdx {
		return idx + 1
	}
	best := -1
	for idx, r := range prefix {
		if isSentenceEnd(r) {
			end := idx + utf8.RuneLen(r)
			if end >= minIdx {
				best = end
			}
		}
	}
	if best > 0 {
		return best
	}
	if idx := strings.LastIndexAny(prefix, " \t"); idx >= minIdx {
		return idx + 1
	}
	return len(prefix)
}

func isSentenceEnd(r rune) bool {
	switch r {
	case '。', '！', '？', '!', '?', '；', ';':
		return true
	default:
		return false
	}
}
