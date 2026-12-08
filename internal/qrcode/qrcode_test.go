package qrcode

import (
	"strings"
	"testing"
)

func TestEncodeProducesSquareBinaryMatrix(t *testing.T) {
	t.Parallel()
	matrix, err := Encode("vless://6d1f0d6e-2f1c-4c55-9b5f-6a0c1e7b8f10@203.0.113.9:443?security=reality#Tokyo")
	if err != nil {
		t.Fatal(err)
	}
	if matrix.Size <= 0 || len(matrix.Rows) != matrix.Size {
		t.Fatalf("unexpected matrix dimensions: size=%d rows=%d", matrix.Size, len(matrix.Rows))
	}
	hasDark, hasLight := false, false
	for y, row := range matrix.Rows {
		if len(row) != matrix.Size {
			t.Fatalf("row %d length = %d, want %d", y, len(row), matrix.Size)
		}
		for x := range len(row) {
			switch row[x] {
			case '1':
				hasDark = true
			case '0':
				hasLight = true
			default:
				t.Fatalf("unexpected module %q at (%d,%d)", row[x], x, y)
			}
		}
	}
	if !hasDark || !hasLight {
		t.Fatal("expected both dark and light modules in QR matrix")
	}

	// Deterministic output for identical input.
	again, err := Encode("vless://6d1f0d6e-2f1c-4c55-9b5f-6a0c1e7b8f10@203.0.113.9:443?security=reality#Tokyo")
	if err != nil {
		t.Fatal(err)
	}
	if again.Size != matrix.Size || strings.Join(again.Rows, "\n") != strings.Join(matrix.Rows, "\n") {
		t.Fatal("QR encoding is not deterministic")
	}
}
