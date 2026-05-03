//go:build linux

package sdr

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"sync"

	"golang.org/x/sys/unix"
)

// defaultSysfsRoot is the canonical sysfs USB root on Linux. Returned
// from a function (rather than held in a package-level var) so that
// gochecknoglobals stays satisfied; tests inject their own root by
// calling openBackendWithSysfs directly with a t.TempDir() path.
func defaultSysfsRoot() string { return "/sys/bus/usb/devices" }

// USBDEVFS ioctl request codes, transcribed from the Linux kernel header
// include/uapi/linux/usbdevice_fs.h:
//
//	#define USBDEVFS_CLAIMINTERFACE   _IOR('U', 15, unsigned int)
//	#define USBDEVFS_RELEASEINTERFACE _IOR('U', 16, unsigned int)
//
// golang.org/x/sys/unix v0.43.0 does not export these. Hardcoding the
// encoded values is portable across linux/amd64 and linux/arm64 because
// _IOR is computed from architecture-independent bit positions — only
// the kernel header's symbol table varies.
//
// To verify or refresh these values on any Linux host:
//
//   - Read the macro definitions:
//     grep 'USBDEVFS_\(CLAIM\|RELEASE\)INTERFACE' /usr/include/linux/usbdevice_fs.h
//
//   - Resolve the macros to numeric values by compiling a tiny program:
//
//     cat > /tmp/u.c <<'C'
//     #include <linux/usbdevice_fs.h>
//     #include <stdio.h>
//     int main(void) {
//     printf("claim=0x%x\nrelease=0x%x\n",
//     USBDEVFS_CLAIMINTERFACE, USBDEVFS_RELEASEINTERFACE);
//     }
//     C
//     cc /tmp/u.c -o /tmp/u && /tmp/u
//
//   - Reference manpage: man 2 ioctl_usbfs
//
//   - Upstream source (mirrored on bootlin):
//     https://elixir.bootlin.com/linux/latest/source/include/uapi/linux/usbdevice_fs.h
//
// The _IOC encoding scheme that produces the actual hex values lives in
// include/uapi/asm-generic/ioctl.h on the same kernel tree.
const (
	usbdevfsClaimInterface   uint = 0x8004550f
	usbdevfsReleaseInterface uint = 0x80045510
)

// errReadNotImplemented is the placeholder returned by Read until M5
// wires the bulk-URB ring. Internal because callers should treat it as a
// transient stub, not part of the long-term API surface.
var errReadNotImplemented = errors.New("sdr: bulk read not yet implemented (planned for M5)")

// linuxBackend owns a usbfs file descriptor with one claimed interface.
// It does not yet drive bulk transfers — that is M5's responsibility.
// The mu/closed pair makes Close idempotent and safe under concurrent
// callers (e.g. a Read goroutine plus a context-cancellation watchdog).
type linuxBackend struct {
	dev    *os.File
	iface  uint32
	mu     sync.Mutex
	closed bool
}

//nolint:ireturn // backend is the polymorphic seam between platform builds.
func openBackend(cfg config) (backend, error) {
	return openBackendWithSysfs(cfg, defaultSysfsRoot())
}

// openBackendWithSysfs is the testable form of openBackend: the sysfs
// root is a parameter, so test cases can each use their own t.TempDir()
// and run with t.Parallel(). Production paths reach this through
// openBackend with the real /sys/bus/usb/devices root.
//
//nolint:ireturn // backend is the polymorphic seam between platform builds.
func openBackendWithSysfs(cfg config, root string) (backend, error) {
	devs, err := enumerate(root)
	if err != nil {
		// Some container or chroot environments lack /sys; surfacing that
		// as ErrNoDevice keeps callers' error handling uniform with the
		// "no dongle plugged in" case.
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("%w: sysfs %q missing", ErrNoDevice, root)
		}

		return nil, err
	}

	if cfg.deviceIndex < 0 || cfg.deviceIndex >= len(devs) {
		return nil, fmt.Errorf("%w: index=%d, found=%d", ErrNoDevice, cfg.deviceIndex, len(devs))
	}

	usb := devs[cfg.deviceIndex]

	device, err := os.OpenFile(usb.devNode, os.O_RDWR, 0)
	if err != nil {
		return nil, fmt.Errorf("sdr: open %s: %w", usb.devNode, err)
	}

	if err := claimInterface(device, 0); err != nil {
		// Roll back the open: leaving the fd around would leak a kernel
		// handle if the kernel rejected the claim (e.g. the dvb_usb_rtl28xxu
		// driver still has the interface, or another userland process owns it).
		_ = device.Close()

		return nil, fmt.Errorf("sdr: claim interface 0 on %s: %w", usb.devNode, err)
	}

	return &linuxBackend{dev: device, iface: 0}, nil
}

// claimInterface and releaseInterface wrap the USBDEVFS_*INTERFACE ioctls.
// Both take a pointer to an unsigned int holding the interface number;
// IoctlSetPointerInt handles the indirection on our behalf.
func claimInterface(dev *os.File, iface uint32) error {
	if err := unix.IoctlSetPointerInt(int(dev.Fd()), usbdevfsClaimInterface, int(iface)); err != nil {
		return fmt.Errorf("ioctl USBDEVFS_CLAIMINTERFACE: %w", err)
	}

	return nil
}

func releaseInterface(dev *os.File, iface uint32) error {
	if err := unix.IoctlSetPointerInt(int(dev.Fd()), usbdevfsReleaseInterface, int(iface)); err != nil {
		return fmt.Errorf("ioctl USBDEVFS_RELEASEINTERFACE: %w", err)
	}

	return nil
}

// Read is a placeholder until M5. Honouring ctx.Err() lets the caller
// bail out of any wait loops they wrap around Read once the real bulk
// path is in place.
func (*linuxBackend) Read(ctx context.Context, _ []byte) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, fmt.Errorf("sdr: read cancelled: %w", err)
	}

	return 0, errReadNotImplemented
}

// Close releases the USB interface and closes the file descriptor.
// Releasing must precede the close: closing the fd alone leaves the
// kernel's claim record pinned until the device is physically unplugged,
// which would block subsequent demod1090 invocations.
func (b *linuxBackend) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.closed {
		return nil
	}

	b.closed = true

	var firstErr error
	if err := releaseInterface(b.dev, b.iface); err != nil {
		firstErr = fmt.Errorf("sdr: release interface: %w", err)
	}

	if err := b.dev.Close(); err != nil && firstErr == nil {
		firstErr = fmt.Errorf("sdr: close device: %w", err)
	}

	return firstErr
}
