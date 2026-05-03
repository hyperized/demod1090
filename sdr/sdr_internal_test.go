package sdr

import "testing"

func TestDefaultCenterFreqHz(t *testing.T) {
	t.Parallel()

	if DefaultCenterFreqHz != 1_090_000_000 {
		t.Fatalf("DefaultCenterFreqHz = %d, want 1_090_000_000", DefaultCenterFreqHz)
	}
}

func TestDefaultSampleRateHz(t *testing.T) {
	t.Parallel()

	if DefaultSampleRateHz != 2_400_000 {
		t.Fatalf("DefaultSampleRateHz = %d, want 2_400_000", DefaultSampleRateHz)
	}
}

func TestGainAGCSentinel(t *testing.T) {
	t.Parallel()

	if GainAGC >= 0 {
		t.Fatalf("GainAGC = %d, want negative sentinel", GainAGC)
	}
}
