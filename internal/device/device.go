// Package device reports the running MU300-family device name.
package device

import (
	"os/exec"
	"strings"
	"sync"
)

var (
	once       sync.Once
	short, disp string
)

// Names returns the short identifier (as reported by mu300-device) and the
// human display name for the running device, e.g. ("f50", "F50") or
// ("u30air", "U30 Air"). It falls back to ("mu300", "MU300").
func Names() (string, string) {
	once.Do(func() {
		short, disp = "mu300", "MU300"
		out, err := exec.Command("/opt/mu300/bin/mu300-device").Output()
		if err != nil {
			return
		}
		switch strings.TrimSpace(string(out)) {
		case "f50":
			short, disp = "f50", "F50"
		case "u30air":
			short, disp = "u30air", "U30 Air"
		}
	})
	return short, disp
}

// Short returns the short identifier.
func Short() string { s, _ := Names(); return s }

// Display returns the human display name.
func Display() string { _, d := Names(); return d }
