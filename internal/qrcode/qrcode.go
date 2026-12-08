package qrcode

import (
	"strings"

	"rsc.io/qr"
)

// Matrix is a square QR code represented as rows of "0" (light) and "1" (dark)
// modules, rendered by the console as an inline SVG.
type Matrix struct {
	Size int      `json:"size"`
	Rows []string `json:"rows"`
}

// Encode encodes content as a QR code at medium error correction.
func Encode(content string) (*Matrix, error) {
	code, err := qr.Encode(content, qr.M)
	if err != nil {
		return nil, err
	}
	matrix := &Matrix{Size: code.Size, Rows: make([]string, code.Size)}
	for y := range code.Size {
		var row strings.Builder
		row.Grow(code.Size)
		for x := range code.Size {
			if code.Black(x, y) {
				row.WriteByte('1')
			} else {
				row.WriteByte('0')
			}
		}
		matrix.Rows[y] = row.String()
	}
	return matrix, nil
}
