package icaofilter

import (
	"time"

	"github.com/hyperized/modes"
)

// Admit performs the full classify-then-gate pipeline for one
// decoded frame. Returns the verified ICAO and whether the frame
// should be passed to downstream decoders.
//
// Family A — DF 11 unsolicited, DF 17, DF 18 — carry the ICAO in
// plain bytes 1..3 and require CRC residual == 0. On admit the
// ICAO is added to (or refreshed in) the trust set.
//
// Family B — DF 0, 4, 5, 16, 20, 21 — XOR the ICAO into the CRC
// bytes; the residual IS the candidate ICAO. Admitted only when
// the candidate is currently trusted, which closes the address-
// parity phantom loophole (see the package doc comment).
//
// Other DFs (DF 19 Military ES, any future codepoint not yet
// covered) return (0, false).
//
// Length checks: family A enforces the per-DF length
// (modes.LongFrameBytes for DF 17/18, modes.ShortFrameBytes for
// DF 11). Family B accepts any length — per-DF decoders downstream
// length-check their own payloads.
//
// Unhandled DFs (DF 19 Military ES and any future codepoint not listed)
// fall through to the (0, false) return; that's the documented behaviour.
//
//nolint:exhaustive // see comment immediately above.
func (f *Filter) Admit(frame modes.Frame, residual uint32, now time.Time) (modes.ICAO, bool) {
	if len(frame) == 0 {
		return 0, false
	}

	switch frame.DF() {
	case modes.DFExtendedSquitter, modes.DFNonTransponderES:
		return f.admitFamilyA(frame, residual, modes.LongFrameBytes, now)
	case modes.DFAllCallReply:
		return f.admitFamilyA(frame, residual, modes.ShortFrameBytes, now)
	case modes.DFShortAirAir, modes.DFSurveillanceAlt, modes.DFSurveillanceID,
		modes.DFLongAirAir, modes.DFCommBAltitude, modes.DFCommBIdentity,
		modes.DFCommDExtendedLength:
		return f.admitFamilyB(residual, now)
	}

	return 0, false
}

// admitFamilyA enforces the length + clean-CRC gate and, on
// success, records the embedded ICAO as trusted at now.
func (f *Filter) admitFamilyA(frame modes.Frame, residual uint32, wantLen int, now time.Time) (modes.ICAO, bool) {
	if len(frame) != wantLen || residual != 0 {
		return 0, false
	}

	const icaoOffset = 1 // bytes 1..3 carry the announced ICAO

	icao := extractICAO24(frame, icaoOffset)
	f.Trust(icao, now)

	return icao, true
}

// admitFamilyB accepts the frame iff the candidate ICAO (the CRC
// residual itself) is non-zero and currently in the trust set.
// Zero is rejected explicitly: it's the reserved "no aircraft"
// sentinel per modes.ICAO's contract, and a zero residual on a
// family-B frame almost always means the DF was misclassified
// upstream — the original learnICAO predecessor gated on the same
// non-zero invariant.
func (f *Filter) admitFamilyB(residual uint32, now time.Time) (modes.ICAO, bool) {
	if residual == 0 {
		return 0, false
	}

	candidate := modes.ICAO(residual)
	if !f.IsTrusted(candidate, now) {
		return 0, false
	}

	return candidate, true
}

// extractICAO24 packs three big-endian bytes from data starting at
// offset into the low 24 bits of a modes.ICAO. Mirrors the modes
// package's internal helper of the same name (which is unexported
// over there); reproduced here so this package doesn't depend on
// modes' implementation details.
func extractICAO24(data []byte, offset int) modes.ICAO {
	const (
		highShift = 16
		midShift  = 8
	)

	return modes.ICAO(data[offset])<<highShift |
		modes.ICAO(data[offset+1])<<midShift |
		modes.ICAO(data[offset+2])
}
