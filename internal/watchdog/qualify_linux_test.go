//go:build linux

package watchdog

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

type fakeQualifyDeps struct {
	qualifyDeps
	major, minor uint32
	char         bool
	statErr      error
	options      uint32
	timeout      int
	opened       bool
	closed       bool
	setOption    int
	state        string
}

func newFakeQualifyDeps(t *testing.T) *fakeQualifyDeps {
	t.Helper()
	f := &fakeQualifyDeps{
		major: 10, minor: 130, char: true,
		options: unix.WDIOF_KEEPALIVEPING | unix.WDIOF_MAGICCLOSE,
		timeout: 30, state: "inactive",
	}
	f.qualifyDeps = qualifyDeps{
		statDevice: func(string) (uint32, uint32, bool, error) {
			return f.major, f.minor, f.char, f.statErr
		},
		readFile: os.ReadFile,
		glob:     filepath.Glob,
		open: func(string) (int, error) {
			f.opened = true
			return 7, nil
		},
		close: func(int) error {
			f.closed = true
			return nil
		},
		info: func(int) (*unix.WatchdogInfo, error) {
			info := &unix.WatchdogInfo{Options: f.options}
			copy(info.Identity[:], "fake-watchdog")
			return info, nil
		},
		timeout: func(int) (int, error) { return f.timeout, nil },
		setOptions: func(_ int, option int) error {
			f.setOption = option
			return nil
		},
	}
	return f
}

func makeSysfs(t *testing.T, root, dev string) string {
	t.Helper()
	dir := filepath.Join(root, "class", "watchdog", "wdt0")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"dev":          dev,
		"nowayout":     "0",
		"magic_close":  "1",
		"disable_card": "0",
		"process_exit": "0",
		"state":        "inactive",
	}
	for name, value := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestQualifyValidWatchdog(t *testing.T) {
	root := t.TempDir()
	makeSysfs(t, root, "10:130")
	deps := newFakeQualifyDeps(t)
	q, err := qualifyWith(deps.qualifyDeps, "/dev/watchdog", filepath.Join(root, "class", "watchdog"))
	if err != nil {
		t.Fatal(err)
	}
	if q.Major != 10 || q.Minor != 130 || q.Timeout != 30*time.Second ||
		q.Identity != "fake-watchdog" || !q.MagicClose || !q.DisarmSupported {
		t.Fatalf("qualification = %+v", q)
	}
	if !deps.opened || !deps.closed {
		t.Fatalf("device open/close = %v/%v", deps.opened, deps.closed)
	}
}

func TestQualifyRejectsInvalidDevices(t *testing.T) {
	root := t.TempDir()
	sysfs := filepath.Join(root, "class", "watchdog")
	makeSysfs(t, root, "10:130")

	cases := []struct {
		name  string
		setup func(*fakeQualifyDeps)
	}{
		{"not a character device", func(d *fakeQualifyDeps) { d.char = false }},
		{"no sysfs match", func(d *fakeQualifyDeps) { d.minor = 131 }},
		{"zero timeout", func(d *fakeQualifyDeps) { d.timeout = 0 }},
		{"no keepalive policy", func(d *fakeQualifyDeps) { d.options = unix.WDIOF_MAGICCLOSE }},
		{"stat failure", func(d *fakeQualifyDeps) { d.statErr = errors.New("missing") }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			deps := newFakeQualifyDeps(t)
			tc.setup(deps)
			if _, err := qualifyWith(deps.qualifyDeps, "/dev/watchdog", sysfs); !errors.Is(err, ErrWatchdogDeviceInvalid) {
				t.Fatalf("error = %v, want ErrWatchdogDeviceInvalid", err)
			}
		})
	}
}

func TestDisarmVerification(t *testing.T) {
	root := t.TempDir()
	dir := makeSysfs(t, root, "10:130")
	deps := newFakeQualifyDeps(t)
	q, err := qualifyWith(deps.qualifyDeps, "/dev/watchdog", filepath.Join(root, "class", "watchdog"))
	if err != nil {
		t.Fatal(err)
	}
	if err := disarmWith(deps.qualifyDeps, q); err != nil {
		t.Fatal(err)
	}
	if deps.setOption != unix.WDIOS_DISABLECARD {
		t.Fatalf("set option = %#x, want WDIOS_DISABLECARD", deps.setOption)
	}
	// A close alone is not a disarm: an active state must fail the check.
	if err := os.WriteFile(filepath.Join(dir, "state"), []byte("active\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := disarmWith(deps.qualifyDeps, q); err == nil || !strings.Contains(err.Error(), "still active") {
		t.Fatalf("active state error = %v", err)
	}
	// Nowayout devices are never disarmed.
	q.Nowayout = true
	q.DisarmSupported = false
	if err := disarmWith(deps.qualifyDeps, q); !errors.Is(err, ErrWatchdogDeviceInvalid) {
		t.Fatalf("nowayout disarm error = %v", err)
	}
}
