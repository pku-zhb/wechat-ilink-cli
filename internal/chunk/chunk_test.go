package chunk

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestSplitUTF8PreservesRunesAndByteCap(t *testing.T) {
	sentence := "这是一条用于验证微信 iLink 中文多字节 UTF-8 安全切分的长消息句子。"
	longText := strings.Repeat(sentence, 120)

	parts := SplitUTF8(longText, 300)
	if len(parts) < 20 {
		t.Fatalf("expected multiple chunks, got %d", len(parts))
	}
	for i, p := range parts {
		if !utf8.ValidString(p) {
			t.Fatalf("chunk %d contains invalid UTF-8", i)
		}
		if len(p) > 300 {
			t.Fatalf("chunk %d exceeds 300 bytes (%d)", i, len(p))
		}
	}
}
