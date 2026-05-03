package sdr

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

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

func TestDefaultConfig(t *testing.T) {
	t.Parallel()

	cfg := defaultConfig()
	if cfg.centerFreqHz != DefaultCenterFreqHz {
		t.Errorf("centerFreqHz = %d, want %d", cfg.centerFreqHz, DefaultCenterFreqHz)
	}

	if cfg.sampleRateHz != DefaultSampleRateHz {
		t.Errorf("sampleRateHz = %d, want %d", cfg.sampleRateHz, DefaultSampleRateHz)
	}

	if cfg.gainTenthsDB != GainAGC {
		t.Errorf("gainTenthsDB = %d, want %d", cfg.gainTenthsDB, GainAGC)
	}

	if cfg.deviceIndex != 0 {
		t.Errorf("deviceIndex = %d, want 0", cfg.deviceIndex)
	}
}

func TestWithCenterFreq(t *testing.T) {
	t.Parallel()

	cfg := defaultConfig()
	WithCenterFreq(978_000_000)(&cfg)

	if cfg.centerFreqHz != 978_000_000 {
		t.Fatalf("centerFreqHz = %d, want 978_000_000", cfg.centerFreqHz)
	}
}

func TestWithSampleRate(t *testing.T) {
	t.Parallel()

	cfg := defaultConfig()
	WithSampleRate(2_000_000)(&cfg)

	if cfg.sampleRateHz != 2_000_000 {
		t.Fatalf("sampleRateHz = %d, want 2_000_000", cfg.sampleRateHz)
	}
}

func TestWithGain(t *testing.T) {
	t.Parallel()

	cfg := defaultConfig()
	WithGain(420)(&cfg)

	if cfg.gainTenthsDB != 420 {
		t.Fatalf("gainTenthsDB = %d, want 420", cfg.gainTenthsDB)
	}
}

func TestWithDevice(t *testing.T) {
	t.Parallel()

	cfg := defaultConfig()
	WithDevice(2)(&cfg)

	if cfg.deviceIndex != 2 {
		t.Fatalf("deviceIndex = %d, want 2", cfg.deviceIndex)
	}
}

func TestPackUSBID(t *testing.T) {
	t.Parallel()

	got := packUSBID(0x0bda, 0x2838)

	const want uint32 = 0x0bda2838
	if got != want {
		t.Fatalf("packUSBID = %#x, want %#x", got, want)
	}
}

// fakeDevice writes the four sysfs attribute files that readUSBDevice
// requires under root/<name>. Helper centralises the file layout so
// individual tests can focus on the behaviour they exercise. The bus
// number is hardcoded — no current test needs to vary it, and varying
// would just add noise to the call sites.
func fakeDevice(t *testing.T, root, name, vid, pid, dev string) {
	t.Helper()

	dir := filepath.Join(root, name)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}

	files := map[string]string{
		"idVendor":  vid,
		"idProduct": pid,
		"busnum":    "1",
		"devnum":    dev,
	}

	for f, content := range files {
		if err := os.WriteFile(filepath.Join(dir, f), []byte(content+"\n"), 0o600); err != nil {
			t.Fatalf("write %s: %v", f, err)
		}
	}
}

func TestEnumerateFindsKnownRTLSDR(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	fakeDevice(t, root, "1-2", "0bda", "2838", "5")

	devs, err := enumerate(root)
	if err != nil {
		t.Fatalf("enumerate: %v", err)
	}

	if len(devs) != 1 {
		t.Fatalf("found %d devices, want 1", len(devs))
	}

	got := devs[0]
	if got.vendorID != 0x0bda || got.productID != 0x2838 {
		t.Errorf("VID:PID = %04x:%04x, want 0bda:2838", got.vendorID, got.productID)
	}

	if got.busNum != 1 || got.devNum != 5 {
		t.Errorf("bus:dev = %d:%d, want 1:5", got.busNum, got.devNum)
	}

	const wantNode = "/dev/bus/usb/001/005"
	if got.devNode != wantNode {
		t.Errorf("devNode = %q, want %q", got.devNode, wantNode)
	}
}

func TestEnumerateSkipsUnknownVendor(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	fakeDevice(t, root, "1-3", "1234", "abcd", "6")

	devs, err := enumerate(root)
	if err != nil {
		t.Fatalf("enumerate: %v", err)
	}

	if len(devs) != 0 {
		t.Fatalf("found %d devices, want 0 (unknown VID:PID)", len(devs))
	}
}

func TestEnumerateSkipsInterfaceDirs(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	// "1-0:1.0"-style directories are USB *interface* nodes, not devices,
	// and lack the idVendor/idProduct quartet.
	if err := os.MkdirAll(filepath.Join(root, "1-0:1.0"), 0o750); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	devs, err := enumerate(root)
	if err != nil {
		t.Fatalf("enumerate: %v", err)
	}

	if len(devs) != 0 {
		t.Fatalf("found %d devices, want 0", len(devs))
	}
}

func TestEnumerateSkipsPartialEntries(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	// Directory exists but lacks idVendor — simulates a hotplug race.
	if err := os.MkdirAll(filepath.Join(root, "1-4"), 0o750); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	devs, err := enumerate(root)
	if err != nil {
		t.Fatalf("enumerate: %v", err)
	}

	if len(devs) != 0 {
		t.Fatalf("found %d devices, want 0", len(devs))
	}
}

func TestEnumerateRejectsMissingRoot(t *testing.T) {
	t.Parallel()

	_, err := enumerate(filepath.Join(t.TempDir(), "does-not-exist"))
	if err == nil {
		t.Fatal("expected error for missing root, got nil")
	}
}

func TestReadSizedUintRejectsBadHex(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	path := filepath.Join(root, "idVendor")

	if err := os.WriteFile(path, []byte("not-hex\n"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	if _, err := readHexU16(path); err == nil {
		t.Fatal("expected parse error, got nil")
	}
}

func TestReadSizedUintRejectsMissingFile(t *testing.T) {
	t.Parallel()

	if _, err := readDecU16(filepath.Join(t.TempDir(), "absent")); err == nil {
		t.Fatal("expected read error, got nil")
	}
}

// errFakeRead and errFakeClose are static so tests can assert via
// errors.Is. err113 forbids ad-hoc errors.New inside test bodies because
// equality checks against ad-hoc errors are fragile; static sentinels
// give us identity that survives wrapping.
var (
	errFakeRead  = errors.New("fake backend read failure")
	errFakeClose = errors.New("fake backend close failure")
)

// fakeBackend lets tests exercise the Receiver pass-through behaviour
// without a real USB device. It captures whether Close has been called
// so individual cases can assert that Close propagates without skipping
// the inner backend.
type fakeBackend struct {
	readErr     error
	readN       int
	closeErr    error
	closeCalled bool
}

func (f *fakeBackend) Read(_ context.Context, _ []byte) (int, error) {
	return f.readN, f.readErr
}

func (f *fakeBackend) Close() error {
	f.closeCalled = true

	return f.closeErr
}

func TestReceiverReadDelegatesToBackend(t *testing.T) {
	t.Parallel()

	fake := &fakeBackend{readN: 7, readErr: errFakeRead}
	rcv := &Receiver{cfg: defaultConfig(), backend: fake}

	n, err := rcv.Read(context.Background(), make([]byte, 16))
	if n != 7 {
		t.Errorf("n = %d, want 7", n)
	}

	if !errors.Is(err, errFakeRead) {
		t.Errorf("err = %v, want errFakeRead", err)
	}
}

func TestReceiverCloseDelegatesToBackend(t *testing.T) {
	t.Parallel()

	fake := &fakeBackend{closeErr: errFakeClose}
	rcv := &Receiver{cfg: defaultConfig(), backend: fake}

	if err := rcv.Close(); !errors.Is(err, errFakeClose) {
		t.Errorf("err = %v, want errFakeClose", err)
	}

	if !fake.closeCalled {
		t.Error("backend Close was not called")
	}
}
