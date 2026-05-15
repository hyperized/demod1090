// Package icaofilter keeps a recent set of ICAO 24-bit addresses
// seen in CRC-verified Mode S frames, so callers can reject the
// phantom-ICAO bloom that random RF noise drives through the
// address-parity downlink formats.
//
// # The problem
//
// Mode S downlink frames fall into two families:
//
//   - Family A (DF 11 unsolicited, DF 17, DF 18) puts the
//     transmitting ICAO in plain bytes 1..3 and uses a plain
//     CRC over the message. A clean reception has CRC residual
//     == 0, so the receiver can verify the frame on its own.
//
//   - Family B (DF 0, 4, 5, 16, 20, 21) XORs the ICAO into the
//     CRC bytes before transmitting ("address-parity overlay").
//     The receiver computes the CRC over the message and gets
//     the ICAO back as the residual. There is no zero-check:
//     every 24-bit value is a structurally valid candidate ICAO.
//
// The asymmetry means a stray 14 bytes of noise that happens to
// land in a family-B-shaped slot mints a fresh 24-bit "ICAO" and
// look indistinguishable from a real plane responding to ATC.
// In dense RF environments, the phantom rate dwarfs real traffic,
// flooding any aircraft-tracking surface with one-frame ghost
// contacts that never produce positions or callsigns.
//
// # The fix
//
// dump1090 / readsb call it icao_filter: keep a TTL'd set of ICAOs
// seen in a verified family-A frame, and only admit a family-B
// candidate whose decoded ICAO is currently in the set. Phantoms
// vanish (random noise hits a ~tens-of-entries set with probability
// ~tens/16M ≈ 1e-6); real planes stay because every position-
// equipped aircraft emits DF 17 every ~0.5 s, so trust is
// established within a frame of first contact.
//
// Usage
//
//	filter := icaofilter.New(icaofilter.WithWindow(60*time.Second))
//	go filter.RunCleanup(ctx, 30*time.Second)
//
//	// Per decoded frame:
//	icao, ok := filter.Admit(frame, crcResidual, time.Now())
//	if !ok { return }
//	// ... handle frame with the admitted ICAO
//
// Admit handles both families and the trust gating internally. For
// finer-grained workflows, Trust / IsTrusted expose the underlying
// set directly.
package icaofilter
