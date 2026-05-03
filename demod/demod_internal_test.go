package demod

import "testing"

func TestFrameLengthConstants(t *testing.T) {
	t.Parallel()

	if ShortFrameBytes*8 != 56 {
		t.Fatalf("ShortFrameBytes*8 = %d, want 56", ShortFrameBytes*8)
	}

	if LongFrameBytes*8 != 112 {
		t.Fatalf("LongFrameBytes*8 = %d, want 112", LongFrameBytes*8)
	}
}

func TestPreambleMicroseconds(t *testing.T) {
	t.Parallel()

	if PreambleMicroseconds != 8 {
		t.Fatalf("PreambleMicroseconds = %d, want 8", PreambleMicroseconds)
	}
}
