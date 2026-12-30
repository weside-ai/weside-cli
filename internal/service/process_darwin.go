package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os/exec"
	"regexp"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// The system has no such bond; the next service ends what is left.
func groupOfItsOwn(bool) *syscall.SysProcAttr { return &syscall.SysProcAttr{Setpgid: true} }

const zombie = 5 // SZOMB of sys/proc.h

// startOf is the time a process was started at, "" when it is gone.
func startOf(pid int) string {
	k, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || int(k.Proc.P_pid) != pid || k.Proc.P_stat == zombie {
		return ""
	}
	at := k.Proc.P_starttime
	return fmt.Sprintf("%d.%06d", at.Sec, at.Usec)
}

var platformUUID = regexp.MustCompile(`"IOPlatformUUID" = "([^"]+)"`)

func machineID() string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/usr/sbin/ioreg", "-rd1", "-c", "IOPlatformExpertDevice").Output()
	if found := platformUUID.FindSubmatch(out); err == nil && found != nil {
		return hashID(string(found[1]))
	}
	return ""
}

// The system's own id is not written down.
func hashID(id string) string {
	sum := sha256.Sum256([]byte("weside crew service:" + id))
	return hex.EncodeToString(sum[:])
}
