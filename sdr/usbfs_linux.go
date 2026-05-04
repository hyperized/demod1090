//go:build linux

package sdr

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"sync"
	"syscall"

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

// errReadNotImplemented is the placeholder returned by Read until the
// bulk-URB ring lands. Internal because callers should treat it as a
// transient stub, not part of the long-term API surface.
var errReadNotImplemented = errors.New(
	"sdr: bulk read is not yet implemented; this build of demod1090 " +
		"can open and initialise an RTL-SDR but cannot stream samples",
)

// linuxBackend owns a usbfs file descriptor with one claimed interface.
// It does not yet drive bulk transfers — that path is reserved for the
// URB-ring implementation. The mu/closed pair makes Close idempotent
// and safe under concurrent callers (e.g. a Read goroutine plus a
// context-cancellation watchdog).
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
			return nil, fmt.Errorf(
				"%w: sysfs %q missing (mount /sys, or run the container with --privileged)",
				ErrNoDevice, root)
		}

		return nil, err
	}

	if len(devs) == 0 {
		return nil, fmt.Errorf(
			"%w: no matching dongles in %s "+
				"(run `lsusb -d 0bda:` to confirm the dongle is connected; "+
				"unrecognised clones need an entry added to rtlsdrUSBIDs)",
			ErrNoDevice, root)
	}

	if cfg.deviceIndex < 0 || cfg.deviceIndex >= len(devs) {
		return nil, fmt.Errorf(
			"%w: index=%d but only %d dongle(s) enumerated; valid range is 0..%d",
			ErrNoDevice, cfg.deviceIndex, len(devs), len(devs)-1)
	}

	usb := devs[cfg.deviceIndex]

	device, err := os.OpenFile(usb.devNode, os.O_RDWR, 0)
	if err != nil {
		return nil, wrapOpenError(usb.devNode, err)
	}

	if err := claimInterface(device, 0); err != nil {
		// Roll back the open: leaving the fd around would leak a kernel
		// handle if the kernel rejected the claim (e.g. the
		// dvb_usb_rtl28xxu driver still has the interface).
		_ = device.Close()

		return nil, wrapClaimError(usb, err)
	}

	back := &linuxBackend{dev: device, iface: 0}

	chip := newRTL2832U(back)
	if err := chip.Init(); err != nil {
		// The chip rejected baseband init. Most often the dongle is
		// stuck in DVB-T mode from a prior session; closing the
		// handle and reopening usually clears it.
		_ = back.Close()

		return nil, fmt.Errorf("sdr: %w (try unplug+replug, or `usbreset %s`)", err, usb.devNode)
	}

	if _, err := chip.SetSampleRate(cfg.sampleRateHz); err != nil {
		_ = back.Close()

		return nil, fmt.Errorf("sdr: configure sample rate: %w", err)
	}

	tuner, err := NewR860(chip, referenceClockHz)
	if err != nil {
		_ = back.Close()

		return nil, fmt.Errorf("sdr: attach tuner: %w", err)
	}

	if err := chip.SetCenterFreq(cfg.centerFreqHz, tuner); err != nil {
		_ = back.Close()

		return nil, fmt.Errorf(
			"sdr: configure centre frequency to %d Hz: %w "+
				"(check the requested RF is within the tuner's 28 MHz..1.766 GHz range, "+
				"and that antenna/cable losses leave enough signal for PLL lock)",
			cfg.centerFreqHz, err)
	}

	return back, nil
}

// wrapOpenError translates an os.OpenFile failure on /dev/bus/usb/...
// into a message that names the most likely fix. EACCES is the
// dominant cause on stock Linux because the device node is root:root
// 0664 by default.
func wrapOpenError(devNode string, err error) error {
	switch {
	case errors.Is(err, syscall.EACCES):
		return fmt.Errorf(
			"sdr: open %s: permission denied "+
				`(install a udev rule like SUBSYSTEM=="usb", ATTRS{idVendor}=="0bda", `+
				`MODE="0660", GROUP="plugdev" and add your user to plugdev; `+
				"or run with sudo for a one-off): %w",
			devNode, err)
	case errors.Is(err, syscall.ENOENT):
		return fmt.Errorf(
			"sdr: open %s: device node missing "+
				"(dongle was likely unplugged between enumerate() and OpenFile()): %w",
			devNode, err)
	default:
		return fmt.Errorf("sdr: open %s: %w", devNode, err)
	}
}

// wrapClaimError translates a USBDEVFS_CLAIMINTERFACE failure into a
// message that names the most likely fix. EBUSY is the dominant
// cause: the kernel's dvb_usb_rtl28xxu driver auto-binds to RTL-SDR
// dongles and holds the interface.
func wrapClaimError(usb usbDevice, err error) error {
	if errors.Is(err, syscall.EBUSY) {
		return fmt.Errorf(
			"sdr: claim interface 0 on %s: device busy "+
				"(unbind the kernel driver: "+
				"`echo %d-%d | sudo tee /sys/bus/usb/drivers/dvb_usb_rtl28xxu/unbind` "+
				"or blacklist it via `echo blacklist dvb_usb_rtl28xxu >> /etc/modprobe.d/blacklist-rtl.conf`): %w",
			usb.devNode, usb.busNum, usb.devNum, err)
	}

	return fmt.Errorf("sdr: claim interface 0 on %s: %w", usb.devNode, err)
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

// Read is a placeholder until bulk transfers land. Honouring
// ctx.Err() lets the caller bail out of any wait loops they wrap
// around Read once the real bulk path is in place.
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
