//go:build linux

package watchdog

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

var (
	// ErrWatchdogDeviceInvalid means the path is not a qualified watchdog.
	ErrWatchdogDeviceInvalid = errors.New("watchdog device is invalid")
)

const sysfsWatchdogRoot = "/sys/class/watchdog"

// Qualification is the evidence collected from a watchdog before the agent
// is allowed to arm it.
type Qualification struct {
	Path            string
	Major           uint32
	Minor           uint32
	SysfsPath       string
	Identity        string
	Timeout         time.Duration
	Options         uint32
	Nowayout        bool
	MagicClose      bool
	DisableCard     bool
	ProcessExit     bool
	DisarmSupported bool
}

type qualifyDeps struct {
	statDevice func(path string) (major, minor uint32, char bool, err error)
	readFile   func(path string) ([]byte, error)
	glob       func(pattern string) ([]string, error)
	open       func(path string) (int, error)
	close      func(fd int) error
	info       func(fd int) (*unix.WatchdogInfo, error)
	timeout    func(fd int) (int, error)
	setOptions func(fd int, option int) error
}

func productionQualifyDeps() qualifyDeps {
	return qualifyDeps{
		statDevice: func(path string) (uint32, uint32, bool, error) {
			var st unix.Stat_t
			if err := unix.Stat(path, &st); err != nil {
				return 0, 0, false, err
			}
			char := st.Mode&unix.S_IFMT == unix.S_IFCHR
			return unix.Major(st.Rdev), unix.Minor(st.Rdev), char, nil
		},
		readFile:   os.ReadFile,
		glob:       filepath.Glob,
		open:       func(path string) (int, error) { return unix.Open(path, unix.O_RDWR|unix.O_CLOEXEC, 0) },
		close:      unix.Close,
		info:       unix.IoctlGetWatchdogInfo,
		timeout:    func(fd int) (int, error) { return unix.IoctlGetInt(fd, unix.WDIOC_GETTIMEOUT) },
		setOptions: func(fd, option int) error { return unix.IoctlSetInt(fd, unix.WDIOC_SETOPTIONS, option) },
	}
}

// Qualify validates a watchdog before arming it. It never substitutes a
// different device and never accepts an unrelated sysfs timeout.
func Qualify(path string) (*Qualification, error) {
	return qualifyWith(productionQualifyDeps(), path, sysfsWatchdogRoot)
}

func qualifyWith(deps qualifyDeps, path, sysfsRoot string) (*Qualification, error) {
	major, minor, char, err := deps.statDevice(path)
	if err != nil {
		return nil, fmt.Errorf("%w: stat %s: %v", ErrWatchdogDeviceInvalid, path, err)
	}
	if !char {
		return nil, fmt.Errorf("%w: %s is not a character device", ErrWatchdogDeviceInvalid, path)
	}
	sysfsPath, err := matchSysfsWatchdog(deps, sysfsRoot, major, minor)
	if err != nil {
		return nil, err
	}
	fd, err := deps.open(path)
	if err != nil {
		return nil, fmt.Errorf("%w: open %s: %v", ErrWatchdogDeviceInvalid, path, err)
	}
	defer func() { _ = deps.close(fd) }()
	info, err := deps.info(fd)
	if err != nil {
		return nil, fmt.Errorf("%w: WDIOC_GETSUPPORT on %s: %v", ErrWatchdogDeviceInvalid, path, err)
	}
	if info.Options&unix.WDIOF_KEEPALIVEPING == 0 {
		return nil, fmt.Errorf("%w: %s has no keepalive/fatal-error policy", ErrWatchdogDeviceInvalid, path)
	}
	seconds, err := deps.timeout(fd)
	if err != nil || seconds <= 0 {
		return nil, fmt.Errorf("%w: %s has no positive watchdog timeout", ErrWatchdogDeviceInvalid, path)
	}
	q := &Qualification{
		Path: path, Major: major, Minor: minor, SysfsPath: sysfsPath,
		Identity: strings.Trim(string(info.Identity[:]), "\x00 "),
		Timeout:  time.Duration(seconds) * time.Second,
		Options:  info.Options,
	}
	q.Nowayout = readBoolFile(deps, filepath.Join(sysfsPath, "nowayout"))
	q.MagicClose = info.Options&unix.WDIOF_MAGICCLOSE != 0 || readBoolFile(deps, filepath.Join(sysfsPath, "magic_close"))
	q.DisableCard = readBoolFile(deps, filepath.Join(sysfsPath, "disable_card"))
	q.ProcessExit = readBoolFile(deps, filepath.Join(sysfsPath, "process_exit"))
	q.DisarmSupported = !q.Nowayout && (q.MagicClose || q.DisableCard)
	return q, nil
}

func matchSysfsWatchdog(deps qualifyDeps, root string, major, minor uint32) (string, error) {
	paths, err := deps.glob(filepath.Join(root, "*", "dev"))
	if err != nil {
		return "", fmt.Errorf("%w: scan %s: %v", ErrWatchdogDeviceInvalid, root, err)
	}
	want := fmt.Sprintf("%d:%d", major, minor)
	for _, path := range paths {
		raw, err := deps.readFile(path)
		if err != nil {
			continue
		}
		if strings.TrimSpace(string(raw)) == want {
			return filepath.Dir(path), nil
		}
	}
	return "", fmt.Errorf("%w: no sysfs watchdog entry matches %s", ErrWatchdogDeviceInvalid, want)
}

func readBoolFile(deps qualifyDeps, path string) bool {
	raw, err := deps.readFile(path)
	if err != nil {
		return false
	}
	switch strings.TrimSpace(string(raw)) {
	case "1", "Y", "y", "yes":
		return true
	default:
		return false
	}
}

// Disarm asks the device to disable its timer and verifies the result. A
// close alone is never treated as a successful disarm.
func Disarm(q *Qualification) error {
	if q == nil {
		return fmt.Errorf("%w: no qualification", ErrWatchdogDeviceInvalid)
	}
	deps := productionQualifyDeps()
	return disarmWith(deps, q)
}

func disarmWith(deps qualifyDeps, q *Qualification) error {
	if !q.DisarmSupported || q.Nowayout {
		return fmt.Errorf("%w: %s does not support safe disarm", ErrWatchdogDeviceInvalid, q.Path)
	}
	fd, err := deps.open(q.Path)
	if err != nil {
		return fmt.Errorf("open watchdog for disarm: %w", err)
	}
	defer func() { _ = deps.close(fd) }()
	if err := deps.setOptions(fd, unix.WDIOS_DISABLECARD); err != nil {
		return fmt.Errorf("disable watchdog: %w", err)
	}
	state, err := deps.readFile(filepath.Join(q.SysfsPath, "state"))
	if err != nil {
		return fmt.Errorf("verify watchdog disarm: %w", err)
	}
	if strings.EqualFold(strings.TrimSpace(string(state)), "active") {
		return fmt.Errorf("watchdog still active after disarm")
	}
	return nil
}
