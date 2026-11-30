//go:build !windows

package main

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// reapWhenTestProcessDies makes sure PID does not outlive this test binary.
//
// t.Cleanup only runs when the test binary exits on its own. A `go test`
// timeout, a SIGKILL or a killed parent shell skips it, and the headless
// browser is then left running for days. On macOS that orphan also registers
// as the "Brave Browser" (or Chrome) application, so launching the real
// browser hands control to an invisible instance and no window appears.
//
// The watchdog is a shell blocked reading a pipe whose only write end lives
// in this process. However this process ends, the kernel closes that end, the
// read returns, and the shell kills PID. It runs in its own process group so
// a signal aimed at the test's group cannot take the watchdog down first.
//
// The returned stop function retires the watchdog without touching PID; call
// it once the caller has stopped PID itself.
func reapWhenTestProcessDies(pid int) (func(), error) {
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	watchdog := exec.Command("/bin/sh", "-c",
		`cat >/dev/null; kill -TERM "$0" 2>/dev/null; sleep 3; kill -KILL "$0" 2>/dev/null`,
		strconv.Itoa(pid))
	watchdog.Stdin = r
	watchdog.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := watchdog.Start(); err != nil {
		_ = r.Close()
		_ = w.Close()
		return nil, err
	}
	_ = r.Close()
	return func() {
		// Kill the whole group (the shell and its cat) before closing the
		// pipe, so closing it cannot trigger the kill of a recycled PID.
		_ = syscall.Kill(-watchdog.Process.Pid, syscall.SIGKILL)
		_ = watchdog.Wait()
		_ = w.Close()
	}, nil
}

const reaperHelperEnv = "ACP_MOBILE_REAPER_HELPER"

// TestBrowserReapedWhenTestProcessIsKilled runs a copy of this test binary
// that starts a long-lived child under the watchdog, SIGKILLs that copy so no
// cleanup can run, and checks the child is taken down anyway.
func TestBrowserReapedWhenTestProcessIsKilled(t *testing.T) {
	if os.Getenv(reaperHelperEnv) == "1" {
		target := exec.Command("sleep", "600")
		if err := target.Start(); err != nil {
			t.Fatal(err)
		}
		if _, err := reapWhenTestProcessDies(target.Process.Pid); err != nil {
			t.Fatal(err)
		}
		fmt.Printf("REAPER_TARGET_PID=%d\n", target.Process.Pid)
		time.Sleep(time.Hour)
		return
	}

	helper := exec.Command(os.Args[0], "-test.run=^TestBrowserReapedWhenTestProcessIsKilled$")
	helper.Env = append(os.Environ(), reaperHelperEnv+"=1")
	stdout, err := helper.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := helper.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = helper.Process.Kill()
		_ = helper.Wait()
	})

	pidCh := make(chan int, 1)
	go func() {
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			if rest, ok := strings.CutPrefix(scanner.Text(), "REAPER_TARGET_PID="); ok {
				if pid, err := strconv.Atoi(rest); err == nil {
					pidCh <- pid
					return
				}
			}
		}
		pidCh <- 0
	}()
	var target int
	select {
	case target = <-pidCh:
	case <-time.After(10 * time.Second):
		t.Fatal("helper never reported the target PID")
	}
	if target == 0 {
		t.Fatal("helper exited without reporting the target PID")
	}
	t.Cleanup(func() { _ = syscall.Kill(target, syscall.SIGKILL) })
	if !processAlive(target) {
		t.Fatalf("target %d is not running before the helper is killed", target)
	}

	if err := helper.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for processAlive(target) {
		if time.Now().After(deadline) {
			t.Fatalf("target %d outlived its killed test process", target)
		}
		time.Sleep(25 * time.Millisecond)
	}
}
