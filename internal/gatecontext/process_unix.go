//go:build !windows

package gatecontext

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
)

func processParentPID(pid int) (int, error) {
	if pid <= 1 {
		return 0, nil
	}
	out, err := PSCommand(pid, "ppid=").Output()
	if err != nil {
		// The authenticated client can disappear only after sending its request;
		// treat an already-gone process as the end of the chain.
		if _, ok := err.(*exec.ExitError); ok {
			return 0, nil
		}
		return 0, err
	}
	value := strings.TrimSpace(string(out))
	if value == "" {
		return 0, nil
	}
	ppid, err := strconv.Atoi(value)
	if err != nil {
		return 0, fmt.Errorf("parse parent pid: %w", err)
	}
	return ppid, nil
}

// PSCommand reads one column of one process for the reads the gate guard rests
// on. The caller being judged chooses neither the program, unless the machine
// has no ps at a fixed path, nor its environment, so times print in UTC.
func PSCommand(pid int, column string) *exec.Cmd {
	cmd := exec.Command(fixedPS(), "-p", strconv.Itoa(pid), "-o", column)
	cmd.Env = []string{"LC_ALL=C", "LANG=C", "TZ=UTC0"}
	return cmd
}

func fixedPS() string {
	for _, path := range []string{"/bin/ps", "/usr/bin/ps"} {
		if _, err := os.Stat(path); err == nil {
			return path
		}
	}
	return "ps"
}
