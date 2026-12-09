package crypto

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"testing"
)

func TestAES128ECBRoundTrip(t *testing.T) {
	key := []byte("0123456789abcdef")
	inputs := [][]byte{
		[]byte(""),
		[]byte("a"),
		[]byte("0123456789abcdef"), // exact block boundary
		bytes.Repeat([]byte("微信iLink加密媒体测试"), 19),
	}
	for _, plain := range inputs {
		ct, err := EncryptAES128ECB(plain, key)
		if err != nil {
			t.Fatalf("encrypt failed: %v", err)
		}
		if len(ct) == 0 || len(ct)%BlockSize != 0 {
			t.Fatalf("unexpected ciphertext length %d", len(ct))
		}
		got, err := DecryptAES128ECB(ct, key)
		if err != nil {
			t.Fatalf("decrypt failed: %v", err)
		}
		if !bytes.Equal(got, plain) {
			t.Fatalf("roundtrip mismatch: got %d bytes, want %d", len(got), len(plain))
		}
	}
}

func TestDecodeWeixinAESKeyFormats(t *testing.T) {
	raw := []byte("fedcba9876543210")
	hexStr := hex.EncodeToString(raw)

	// 1. Direct hex key
	k1, err := DecodeWeixinAESKey(hexStr, "")
	if err != nil || !bytes.Equal(k1, raw) {
		t.Fatalf("hex key decode failed: %v", err)
	}

	// 2. base64(hex(raw)) — outbound / file_item style
	_, b64Hex, err := EncodeOutboundAESKey(raw)
	if err != nil {
		t.Fatal(err)
	}
	k2, err := DecodeWeixinAESKey("", b64Hex)
	if err != nil || !bytes.Equal(k2, raw) {
		t.Fatalf("b64-hex key decode failed: %v", err)
	}

	// 3. base64(raw16) — raw 16-byte media.aes_key style
	b64Raw := base64.StdEncoding.EncodeToString(raw)
	k3, err := DecodeWeixinAESKey("", b64Raw)
	if err != nil || !bytes.Equal(k3, raw) {
		t.Fatalf("b64-raw key decode failed: %v", err)
	}
}
