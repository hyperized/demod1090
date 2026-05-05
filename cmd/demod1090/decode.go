package main

import (
	"errors"
	"fmt"
	"strings"

	"github.com/hyperized/demod1090/demod"
	"github.com/hyperized/modes"
)

// formatDecoded turns a demod.Frame into a human-readable
// one-liner via the modes package. The function is allocation-
// hungry by Go-stdlib standards (it builds a string per frame),
// but that's intentional — the --decode path is for human
// observation, not bulk piping. The hot path stays on hex / Beast.
//
// Output format is space-separated key=value pairs, prefixed by
// the DF mnemonic. Unknown DFs and decode errors fall back to
// "DF<N> <hex>" so the operator never sees a silent drop.
func formatDecoded(frame demod.Frame) string {
	var builder strings.Builder

	mFrame := modes.Frame(frame.Bytes)

	// DFMilitaryES (19) and DFCommDExtendedLength (24..31) fall
	// into the default — we don't decode them yet.
	//
	//nolint:exhaustive // see comment above.
	switch mFrame.DF() {
	case modes.DFAllCallReply:
		formatAllCall(&builder, mFrame, frame.CRC)
	case modes.DFShortAirAir:
		formatACASShort(&builder, mFrame, frame.CRC)
	case modes.DFLongAirAir:
		formatACASLong(&builder, mFrame, frame.CRC)
	case modes.DFSurveillanceAlt:
		formatSurveillanceAlt(&builder, mFrame, frame.CRC)
	case modes.DFSurveillanceID:
		formatSurveillanceID(&builder, mFrame, frame.CRC)
	case modes.DFExtendedSquitter, modes.DFNonTransponderES:
		formatExtendedSquitter(&builder, mFrame)
	case modes.DFCommBAltitude:
		formatCommBAltitude(&builder, mFrame, frame.CRC)
	case modes.DFCommBIdentity:
		formatCommBIdentity(&builder, mFrame, frame.CRC)
	default:
		_, _ = fmt.Fprintf(&builder, "DF%d hex=%X", mFrame.DF(), frame.Bytes)
	}

	if frame.Errors > 0 {
		_, _ = fmt.Fprintf(&builder, " errors=%d", frame.Errors)
	}

	return builder.String()
}

func formatAllCall(builder *strings.Builder, frame modes.Frame, residual uint32) {
	reply, err := modes.DecodeAllCallReply(frame, residual)
	if err != nil {
		_, _ = fmt.Fprintf(builder, "DF11 decode_error=%v", err)

		return
	}

	_, _ = fmt.Fprintf(builder, "DF11 ICAO=%06X capability=%d", uint32(reply.ICAO), reply.Capability)

	if !reply.IsUnsolicited {
		_, _ = fmt.Fprintf(builder, " interrogator=%d", reply.Interrogator)
	}
}

func formatACASShort(builder *strings.Builder, frame modes.Frame, residual uint32) {
	reply, err := modes.DecodeACASShortReply(frame, modes.ICAO(residual))
	if err != nil {
		_, _ = fmt.Fprintf(builder, "DF0 decode_error=%v", err)

		return
	}

	_, _ = fmt.Fprintf(builder, "DF0 ICAO=%06X vs=%d sl=%d ri=%d",
		uint32(reply.ICAO), reply.VerticalStatus, reply.SensitivityLevel, reply.ReplyInformation)

	appendAltitude(builder, reply.AltitudeFeet, reply.AltitudeError)
}

func formatACASLong(builder *strings.Builder, frame modes.Frame, residual uint32) {
	reply, err := modes.DecodeACASLongReply(frame, modes.ICAO(residual))
	if err != nil {
		_, _ = fmt.Fprintf(builder, "DF16 decode_error=%v", err)

		return
	}

	_, _ = fmt.Fprintf(builder, "DF16 ICAO=%06X vs=%d sl=%d ri=%d mv=%X",
		uint32(reply.ICAO), reply.VerticalStatus, reply.SensitivityLevel,
		reply.ReplyInformation, reply.MV)

	appendAltitude(builder, reply.AltitudeFeet, reply.AltitudeError)
}

func formatSurveillanceAlt(builder *strings.Builder, frame modes.Frame, residual uint32) {
	reply, err := modes.DecodeSurveillanceAltitude(frame, modes.ICAO(residual))
	if err != nil {
		_, _ = fmt.Fprintf(builder, "DF4 decode_error=%v", err)

		return
	}

	_, _ = fmt.Fprintf(builder, "DF4 ICAO=%06X fs=%d", uint32(reply.ICAO), reply.FlightStatus)

	appendAltitude(builder, reply.AltitudeFeet, reply.AltitudeError)
}

func formatSurveillanceID(builder *strings.Builder, frame modes.Frame, residual uint32) {
	reply, err := modes.DecodeSurveillanceIdentity(frame, modes.ICAO(residual))
	if err != nil {
		_, _ = fmt.Fprintf(builder, "DF5 decode_error=%v", err)

		return
	}

	_, _ = fmt.Fprintf(builder, "DF5 ICAO=%06X fs=%d squawk=%04d",
		uint32(reply.ICAO), reply.FlightStatus, reply.Squawk)
}

func formatCommBAltitude(builder *strings.Builder, frame modes.Frame, residual uint32) {
	reply, err := modes.DecodeCommBAltitude(frame, modes.ICAO(residual))
	if err != nil {
		_, _ = fmt.Fprintf(builder, "DF20 decode_error=%v", err)

		return
	}

	_, _ = fmt.Fprintf(builder, "DF20 ICAO=%06X fs=%d mb=%X",
		uint32(reply.ICAO), reply.FlightStatus, reply.MB)

	appendAltitude(builder, reply.AltitudeFeet, reply.AltitudeError)

	if callsign, ok := modes.DecodeBDS20Callsign(reply.MB); ok {
		_, _ = fmt.Fprintf(builder, " callsign=%s", callsign)
	}
}

func formatCommBIdentity(builder *strings.Builder, frame modes.Frame, residual uint32) {
	reply, err := modes.DecodeCommBIdentity(frame, modes.ICAO(residual))
	if err != nil {
		_, _ = fmt.Fprintf(builder, "DF21 decode_error=%v", err)

		return
	}

	_, _ = fmt.Fprintf(builder, "DF21 ICAO=%06X fs=%d squawk=%04d mb=%X",
		uint32(reply.ICAO), reply.FlightStatus, reply.Squawk, reply.MB)

	if callsign, ok := modes.DecodeBDS20Callsign(reply.MB); ok {
		_, _ = fmt.Fprintf(builder, " callsign=%s", callsign)
	}
}

func formatExtendedSquitter(builder *strings.Builder, frame modes.Frame) {
	squitter, err := modes.DecodeExtendedSquitter(frame)
	if err != nil && !errors.Is(err, modes.ErrUnsupportedTypeCode) {
		_, _ = fmt.Fprintf(builder, "DF%d decode_error=%v", squitter.DF, err)

		return
	}

	_, _ = fmt.Fprintf(builder, "DF%d ICAO=%06X TC=%d",
		squitter.DF, uint32(squitter.ICAO), squitter.TypeCode)

	formatESMessage(builder, squitter.Message)
}

// formatESMessage appends the per-TC fields for the typed
// Message. Split out of formatExtendedSquitter to keep
// cyclomatic complexity within revive's threshold; the structural
// "DF + ICAO + TC" prefix is the same regardless of the typed
// payload, so this helper handles the variant body.
//
//nolint:exhaustive // unhandled Message types fall through cleanly; structural ICAO + TC line is what gets printed.
func formatESMessage(builder *strings.Builder, msg modes.Message) {
	switch typed := msg.(type) {
	case modes.IdentificationMessage:
		_, _ = fmt.Fprintf(builder, " callsign=%s category=%c%d",
			typed.Callsign, typed.CategorySet, typed.EmitterCategory)
	case modes.AirbornePositionMessage:
		_, _ = fmt.Fprintf(builder, " cpr_lat=%d cpr_lon=%d cpr_format=%d",
			typed.CPR.Latitude, typed.CPR.Longitude, typed.CPR.Format)
		appendAltitude(builder, typed.AltitudeFeet, typed.AltitudeError)
	case modes.SurfacePositionMessage:
		formatSurfacePositionFields(builder, typed)
	case modes.AirborneVelocityMessage:
		formatVelocityFields(builder, typed)
	case modes.AircraftStatusMessage:
		if typed.Subtype == modes.AircraftStatusSubtypeEmergency {
			_, _ = fmt.Fprintf(builder, " emergency=%d squawk=%04d",
				typed.EmergencyState, typed.Squawk)
		}
	case modes.TargetStateMessage:
		_, _ = fmt.Fprintf(builder, " target_state subtype=%d", typed.Subtype)
	case modes.OperationalStatusMessage:
		_, _ = fmt.Fprintf(builder, " operational_status subtype=%d", typed.Subtype)
	default:
		// Unknown / unhandled Message type — structural fields above already shown.
	}
}

func formatSurfacePositionFields(builder *strings.Builder, msg modes.SurfacePositionMessage) {
	_, _ = fmt.Fprintf(builder, " surface cpr_lat=%d cpr_lon=%d cpr_format=%d",
		msg.CPR.Latitude, msg.CPR.Longitude, msg.CPR.Format)

	if msg.GroundSpeedAvailable {
		_, _ = fmt.Fprintf(builder, " gs=%.1fkt", msg.GroundSpeedKnots)
	}

	if msg.HeadingAvailable {
		_, _ = fmt.Fprintf(builder, " heading=%.1f°", msg.HeadingDegrees)
	}
}

func formatVelocityFields(builder *strings.Builder, msg modes.AirborneVelocityMessage) {
	if msg.GroundSpeedAvailable {
		_, _ = fmt.Fprintf(builder, " gs=%.0fkt track=%.1f°",
			msg.GroundSpeedKnots, msg.TrackDegrees)
	}

	if msg.VerticalRateAvailable {
		_, _ = fmt.Fprintf(builder, " vr=%dft/min", msg.VerticalRateFeetMin)
	}
}

// appendAltitude writes an "alt=…" key, falling back to a tagged
// error sentinel for the encodings the decoder doesn't yet split
// (Q=0 Gillham, M=1 metric, GNSS subtypes).
func appendAltitude(builder *strings.Builder, altitudeFeet int, err error) {
	switch {
	case err == nil:
		_, _ = fmt.Fprintf(builder, " alt=%dft", altitudeFeet)
	case errors.Is(err, modes.ErrGillhamUnsupported):
		_, _ = builder.WriteString(" alt=gillham")
	case errors.Is(err, modes.ErrAltitudeMSet):
		_, _ = builder.WriteString(" alt=metric")
	case errors.Is(err, modes.ErrGNSSAltitudeUnsupported):
		_, _ = builder.WriteString(" alt=gnss")
	default:
		_, _ = fmt.Fprintf(builder, " alt_error=%v", err)
	}
}
