//go:build !linux

package watchdog

import (
	"fmt"
	"time"
)

// ErrWatchdogDeviceInvalid means the path is not a qualified watchdog.
var ErrWatchdogDeviceInvalid = fmt.Errorf("watchdog qualification requires Linux")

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

func Qualify(string) (*Qualification, error) {
	return nil, ErrWatchdogDeviceInvalid
}

func Disarm(*Qualification) error {
	return ErrWatchdogDeviceInvalid
}
