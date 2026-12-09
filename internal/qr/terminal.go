package qr

import (
	"strings"

	"rsc.io/qr"
)

// RenderHalfBlock encodes content as a QR code and renders it using compact
// UTF-8 half-block characters suitable for terminal scanning.
func RenderHalfBlock(content string) (string, error) {
	code, err := qr.Encode(content, qr.M)
	if err != nil {
		return "", err
	}
	const border = 2
	total := code.Size + border*2
	isBlack := func(x, y int) bool {
		qx, qy := x-border, y-border
		if qx < 0 || qy < 0 || qx >= code.Size || qy >= code.Size {
			return false // white quiet zone
		}
		return code.Black(qx, qy)
	}

	var sb strings.Builder
	// Render on white background using inverted modules so both dark and light
	// terminals preserve a crisp quiet zone around the finder patterns.
	for y := 0; y < total; y += 2 {
		for x := 0; x < total; x++ {
			topDark := isBlack(x, y)
			botDark := false
			if y+1 < total {
				botDark = isBlack(x, y+1)
			}
			switch {
			case !topDark && !botDark:
				sb.WriteRune('█')
			case !topDark && botDark:
				sb.WriteRune('▀')
			case topDark && !botDark:
				sb.WriteRune('▄')
			default:
				sb.WriteRune(' ')
			}
		}
		sb.WriteByte('\n')
	}
	return sb.String(), nil
}
