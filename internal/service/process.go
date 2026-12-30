//go:build linux || darwin

package service

import (
	"errors"
	"io"
	"os/exec"
	"runtime"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// process names a running process for good: a number alone may be another one's
// by the time it is used.
type process struct {
	PID   int    `json:"pid"`
	Start string `json:"start"` // of the process, as the system tells it
}

func processOf(pid int) process { return process{pid, startOf(pid)} }

func (p process) alive() bool { return p.PID > 0 && p.Start != "" && startOf(p.PID) == p.Start }

// leads reports whether p still runs and leads its own group, so that a signal
// to the group meets nobody else.
func (p process) leads() bool {
	group, err := unix.Getpgid(p.PID)
	return p.alive() && err == nil && group == p.PID
}

// signalGroup reaches the group of one child. To the system 0 is the caller's own
// group and 1 is everything, so neither gets through.
func signalGroup(leader int, sig syscall.Signal) {
	if leader > 1 {
		_ = unix.Kill(-leader, sig)
	}
}

func groupGone(leader int) bool {
	return leader <= 1 || errors.Is(unix.Kill(-leader, 0), unix.ESRCH)
}

// endGroup ends what is in a group and waits until nothing is.
func endGroup(leader int, grace time.Duration) {
	signalGroup(leader, unix.SIGTERM)
	if waitFor(grace, func() bool { return groupGone(leader) }) {
		return
	}
	signalGroup(leader, unix.SIGKILL)
	// Bounded: a dead process nobody collects stays in its group.
	waitFor(5*time.Second, func() bool { return groupGone(leader) })
}

func waitFor(limit time.Duration, done func() bool) bool {
	deadline := time.Now().Add(limit)
	for {
		if done() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// child is a started program with its group.
type child struct {
	process
	done chan struct{} // closed when the whole group is gone
}

// startChild starts a program as the leader of a group of its own. ended is
// called once, when the program and what is left of its group are gone. With
// bound the system ends the program, and it alone, when the service is killed.
func startChild(argv, env []string, dir string, bound bool, out io.Writer, grace time.Duration, ended func(code int)) (*child, error) {
	type started struct {
		c   *child
		err error
	}
	first := make(chan started)
	go func() {
		// Linux ends the child with the thread that started it, not with the
		// process, so this goroutine keeps its thread while the child lives.
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		cmd := exec.Command(argv[0], argv[1:]...)
		cmd.Env, cmd.Dir, cmd.Stdout, cmd.Stderr = env, dir, out, out
		cmd.SysProcAttr = groupOfItsOwn(bound)
		// A program that left the group may hold the output open.
		cmd.WaitDelay = time.Second
		if err := cmd.Start(); err != nil {
			first <- started{nil, err}
			return
		}
		c := &child{processOf(cmd.Process.Pid), make(chan struct{})}
		first <- started{c, nil}
		_ = cmd.Wait()
		endGroup(c.PID, grace)
		close(c.done)
		ended(cmd.ProcessState.ExitCode())
	}()
	s := <-first
	return s.c, s.err
}

// end asks the group to end, makes it end after grace, and waits.
func (c *child) end(grace time.Duration) {
	c.signal(unix.SIGTERM)
	select {
	case <-c.done:
		return
	case <-time.After(grace):
	}
	c.signal(unix.SIGKILL)
	<-c.done
}

// signal leaves a group alone that is gone: its number may be another one's.
func (c *child) signal(sig syscall.Signal) {
	select {
	case <-c.done:
	default:
		signalGroup(c.PID, sig)
	}
}

// endLeftovers ends children a killed service left. Only the ones that are
// still the same process: another one's number is not touched.
func endLeftovers(children []process, grace time.Duration) (ended int) {
	for _, p := range children {
		if p.leads() {
			endGroup(p.PID, grace)
			ended++
		}
	}
	return ended
}
