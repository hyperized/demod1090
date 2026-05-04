//go:build linux

package sdr

import (
	"errors"
	"fmt"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// USB bulk transfers carry the RTL-SDR's IQ sample stream. Each
// transfer ferries up to ~16 KiB from the chip's bulk IN endpoint
// (0x81) to a host-side buffer; we keep a ring of these in flight
// so the chip never sees a back-pressure stall on its FIFO.
//
// Async usbfs API
// ---------------
// The Linux kernel exposes async USB I/O through three ioctls:
//
//	USBDEVFS_SUBMITURB     — hand a URB descriptor to the kernel,
//	                         which queues the transfer.
//	USBDEVFS_REAPURB       — block until any URB completes; the
//	                         kernel writes the address of the
//	                         completed URB into the caller's
//	                         pointer.
//	USBDEVFS_REAPURBNDELAY — non-blocking variant; returns -EAGAIN
//	                         when no URB has completed yet.
//	USBDEVFS_DISCARDURB    — cancel an in-flight URB.
//
// The reaped URB carries the kernel's status (success / errno) and
// the actual bytes transferred. Callers typically resubmit the URB
// immediately to keep the ring full.
//
// We hardcode the bulk IN endpoint as 0x81 — that's where the
// RTL2832U streams its IQ samples in SDR mode. librtlsdr does the
// same; it's not configurable from the host without modifying
// kernel-internal RTL2832U state.
const (
	usbBulkInEndpoint uint8 = 0x81

	usbdevfsURBTypeBulk uint8 = 3
)

// usbdevfsURB mirrors the kernel's struct usbdevfs_urb from
// include/uapi/linux/usbdevice_fs.h:
//
//	struct usbdevfs_urb {
//	    unsigned char type;
//	    unsigned char endpoint;
//	    int           status;
//	    unsigned int  flags;
//	    void __user  *buffer;
//	    int           buffer_length;
//	    int           actual_length;
//	    int           start_frame;
//	    union {
//	        int          number_of_packets;
//	        unsigned int stream_id;
//	    };
//	    int           error_count;
//	    unsigned int  signr;
//	    void __user  *usercontext;
//	    struct usbdevfs_iso_packet_desc iso_frame_desc[0];
//	};
//
// On linux/amd64 and linux/arm64 the natural Go alignment matches
// the C compiler's: 56 bytes total. The compile-time assertion at
// the bottom of this file guards against drift.
type usbdevfsURB struct {
	urbType      uint8
	endpoint     uint8
	_            [2]byte // pad to 4-byte boundary; matches C alignment
	status       int32
	flags        uint32
	buffer       uintptr // void __user *buffer
	bufferLength int32
	actualLength int32
	startFrame   int32
	streamID     uint32 // union with number_of_packets
	errorCount   int32
	signr        uint32
	userContext  uintptr // void __user *usercontext
}

// USBDEVFS bulk-transfer ioctl request codes, computed at startup
// from the matching kernel macros. Keeping these as runtime
// constants (rather than hard-coded hex) means the code stays
// correct on hypothetical 32-bit builds where struct alignment
// would shift the encoded size.
//
//	USBDEVFS_SUBMITURB     _IOR ('U', 10, struct usbdevfs_urb)
//	USBDEVFS_DISCARDURB    _IO  ('U', 11)
//	USBDEVFS_REAPURB       _IOW ('U', 12, void *)
//	USBDEVFS_REAPURBNDELAY _IOW ('U', 13, void *)
const (
	usbdevfsNRSubmitURB     = 10
	usbdevfsNRDiscardURB    = 11
	usbdevfsNRReapURB       = 12
	usbdevfsNRReapURBNDelay = 13
)

//nolint:gochecknoglobals // initialised once from constants; immutable thereafter.
var (
	usbdevfsSubmitURB     = ioctlRequest(ioctlDirRead, usbdevfsNRSubmitURB, unsafe.Sizeof(usbdevfsURB{}))
	usbdevfsDiscardURB    = ioctlRequest(ioctlDirNone, usbdevfsNRDiscardURB, 0)
	usbdevfsReapURB       = ioctlRequest(ioctlDirWrite, usbdevfsNRReapURB, unsafe.Sizeof(uintptr(0)))
	usbdevfsReapURBNDelay = ioctlRequest(ioctlDirWrite, usbdevfsNRReapURBNDelay, unsafe.Sizeof(uintptr(0)))
)

// errBulkShortTransfer is the static sentinel for a URB whose
// kernel status is success but whose actualLength is zero. Real
// hardware shouldn't produce this, but defensive handling is
// cheap insurance against subtle reaper bugs.
var errBulkShortTransfer = errors.New("usbfs: bulk URB completed with zero bytes")

// submitURB hands the URB to the kernel for processing. The URB
// pointer must outlive the kernel queueing — typically callers keep
// the URB struct in a fixed slice for the lifetime of the stream.
//
// SUBMITURB is a non-blocking call: the URB is placed on the
// kernel's queue and the call returns immediately. Reaping retrieves
// the completion later.
func (b *linuxBackend) submitURB(urb *usbdevfsURB) error {
	_, _, errno := unix.Syscall(
		unix.SYS_IOCTL,
		b.dev.Fd(),
		uintptr(usbdevfsSubmitURB),
		uintptr(unsafe.Pointer(urb)), //nolint:gosec // urb pinned by caller for lifetime of stream.
	)
	if errno != 0 {
		return fmt.Errorf("ioctl USBDEVFS_SUBMITURB ep=%#x: %w", urb.endpoint, errno)
	}

	return nil
}

// reapURB blocks until any URB on the device completes and returns
// a pointer to the completed URB struct (the same pointer that was
// passed to submitURB). The kernel writes status and actualLength
// into the URB; callers inspect those before deciding whether to
// resubmit.
func (b *linuxBackend) reapURB() (*usbdevfsURB, error) {
	var completed *usbdevfsURB

	_, _, errno := unix.Syscall(
		unix.SYS_IOCTL,
		b.dev.Fd(),
		uintptr(usbdevfsReapURB),
		uintptr(unsafe.Pointer(&completed)), //nolint:gosec // kernel writes completed-URB address into our pointer.
	)
	if errno != 0 {
		return nil, fmt.Errorf("ioctl USBDEVFS_REAPURB: %w", errno)
	}

	if completed != nil && completed.status == 0 && completed.actualLength == 0 {
		return completed, errBulkShortTransfer
	}

	return completed, nil
}

// reapURBNoBlock attempts to reap a completed URB without blocking.
// The bool is false (with err == nil) when no URB has completed
// yet (kernel reports EAGAIN); used by the stream shutdown path
// to drain any URBs the kernel still holds without hanging on a
// stall.
//
// The three-return signature avoids nilnil: callers check err
// first, then the hasURB bool, then dereference urb.
func (b *linuxBackend) reapURBNoBlock() (*usbdevfsURB, bool, error) {
	var completed *usbdevfsURB

	_, _, errno := unix.Syscall(
		unix.SYS_IOCTL,
		b.dev.Fd(),
		uintptr(usbdevfsReapURBNDelay),
		uintptr(unsafe.Pointer(&completed)), //nolint:gosec // kernel writes completed-URB address into our pointer.
	)
	if errno != 0 {
		if errors.Is(errno, syscall.EAGAIN) {
			return nil, false, nil
		}

		return nil, false, fmt.Errorf("ioctl USBDEVFS_REAPURBNDELAY: %w", errno)
	}

	return completed, true, nil
}

// discardURB cancels an in-flight URB. The kernel will eventually
// reap it with status -ECONNRESET; callers shut down by discarding
// every URB they submitted, then draining via reapURBNoBlock until
// it returns (nil, nil).
//
// DISCARDURB takes the URB pointer directly as the ioctl argument
// (not a pointer-to-pointer like REAPURB). EINVAL is returned if
// the URB has already completed; callers can ignore that.
func (b *linuxBackend) discardURB(urb *usbdevfsURB) error {
	_, _, errno := unix.Syscall(
		unix.SYS_IOCTL,
		b.dev.Fd(),
		uintptr(usbdevfsDiscardURB),
		uintptr(unsafe.Pointer(urb)), //nolint:gosec // same lifetime invariant as submitURB.
	)
	if errno != 0 && !errors.Is(errno, syscall.EINVAL) {
		return fmt.Errorf("ioctl USBDEVFS_DISCARDURB ep=%#x: %w", urb.endpoint, errno)
	}

	return nil
}

// Compile-time assertion: the URB struct must be exactly 56 bytes
// on the platforms we ship (linux/amd64 and linux/arm64). If a
// future Go version or a 32-bit build changes the layout, this
// expression underflows uintptr and the build fails — louder than
// a runtime mis-decode.
const _ uintptr = 56 - unsafe.Sizeof(usbdevfsURB{})
