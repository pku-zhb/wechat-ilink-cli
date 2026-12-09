package crypto

import (
	"bytes"
	"crypto/aes"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
)

const BlockSize = aes.BlockSize // 16 bytes

var (
	ErrInvalidKeyLength  = errors.New("aes-128 key must be 16 bytes")
	ErrInvalidCiphertext = errors.New("ciphertext must be non-empty multiple of 16 bytes")
	ErrInvalidPadding    = errors.New("invalid pkcs7 padding")
)

// PKCS7Pad pads data to a multiple of BlockSize (16 bytes).
func PKCS7Pad(data []byte) []byte {
	padLen := BlockSize - (len(data) % BlockSize)
	padding := bytes.Repeat([]byte{byte(padLen)}, padLen)
	out := make([]byte, len(data)+padLen)
	copy(out, data)
	copy(out[len(data):], padding)
	return out
}

// PKCS7Unpad validates and removes PKCS#7 padding.
func PKCS7Unpad(data []byte) ([]byte, error) {
	if len(data) == 0 || len(data)%BlockSize != 0 {
		return nil, ErrInvalidPadding
	}
	padLen := int(data[len(data)-1])
	if padLen < 1 || padLen > BlockSize || padLen > len(data) {
		return nil, ErrInvalidPadding
	}
	for i := len(data) - padLen; i < len(data); i++ {
		if data[i] != byte(padLen) {
			return nil, ErrInvalidPadding
		}
	}
	out := make([]byte, len(data)-padLen)
	copy(out, data[:len(data)-padLen])
	return out, nil
}

// EncryptAES128ECB encrypts plaintext using AES-128-ECB with PKCS#7 padding.
func EncryptAES128ECB(plaintext, key []byte) ([]byte, error) {
	if len(key) != BlockSize {
		return nil, ErrInvalidKeyLength
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	padded := PKCS7Pad(plaintext)
	out := make([]byte, len(padded))
	for offset := 0; offset < len(padded); offset += BlockSize {
		block.Encrypt(out[offset:offset+BlockSize], padded[offset:offset+BlockSize])
	}
	return out, nil
}

// DecryptAES128ECB decrypts ciphertext using AES-128-ECB and strips PKCS#7 padding.
func DecryptAES128ECB(ciphertext, key []byte) ([]byte, error) {
	if len(key) != BlockSize {
		return nil, ErrInvalidKeyLength
	}
	if len(ciphertext) == 0 || len(ciphertext)%BlockSize != 0 {
		return nil, ErrInvalidCiphertext
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	padded := make([]byte, len(ciphertext))
	for offset := 0; offset < len(ciphertext); offset += BlockSize {
		block.Decrypt(padded[offset:offset+BlockSize], ciphertext[offset:offset+BlockSize])
	}
	return PKCS7Unpad(padded)
}

// EncodeOutboundAESKey encodes a 16-byte raw key into the base64(hex(key)) format
// expected by iLink outbound image_item / file_item payloads.
func EncodeOutboundAESKey(key []byte) (hexKey string, b64HexKey string, err error) {
	if len(key) != BlockSize {
		return "", "", ErrInvalidKeyLength
	}
	hexKey = hex.EncodeToString(key)
	b64HexKey = base64.StdEncoding.EncodeToString([]byte(hexKey))
	return hexKey, b64HexKey, nil
}

// DecodeWeixinAESKey decodes an inbound iLink media AES key.
// iLink items carry either a 32-char hex `aeskey` or a base64 `media.aes_key`
// whose decoded bytes are either 16 raw bytes or 32 ASCII hex bytes.
func DecodeWeixinAESKey(hexKey, b64Key string) ([]byte, error) {
	hexKey = strings.TrimSpace(hexKey)
	if hexKey != "" {
		raw, err := hex.DecodeString(hexKey)
		if err != nil || len(raw) != BlockSize {
			return nil, ErrInvalidKeyLength
		}
		return raw, nil
	}
	b64Key = strings.TrimSpace(b64Key)
	if b64Key == "" {
		return nil, nil
	}
	decoded, err := base64.StdEncoding.DecodeString(b64Key)
	if err != nil {
		return nil, ErrInvalidKeyLength
	}
	if len(decoded) == 32 {
		raw, err := hex.DecodeString(string(decoded))
		if err != nil || len(raw) != BlockSize {
			return nil, ErrInvalidKeyLength
		}
		return raw, nil
	}
	if len(decoded) != BlockSize {
		return nil, ErrInvalidKeyLength
	}
	return decoded, nil
}
