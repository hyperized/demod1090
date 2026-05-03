package beast

import "testing"

func TestBeastConstants(t *testing.T) {
	t.Parallel()

	if EscapeByte != 0x1a {
		t.Fatalf("EscapeByte = %#x, want 0x1a", EscapeByte)
	}

	if TypeModeShort == TypeModeLong {
		t.Fatal("TypeModeShort and TypeModeLong must differ")
	}
}
