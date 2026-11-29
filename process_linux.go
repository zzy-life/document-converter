package main

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"syscall"
	"time"
	"unsafe"
)

func runProcess(ctx context.Context, cmd *exec.Cmd) error {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// Own cancellation and reaping so the group leader's PID cannot be reused before cleanup.
	cmd.Cancel = nil
	cmd.WaitDelay = 0
	if err := cmd.Start(); err != nil {
		return err
	}

	exited := make(chan error, 1)
	go func() { exited <- waitForProcessExit(cmd.Process.Pid) }()
	var observeErr error
	select {
	case observeErr = <-exited:
	case <-ctx.Done():
		// The leader has not been reaped, so this PGID still belongs to this task.
		syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		// Also terminate the direct process if it changed its group after startup.
		cmd.Process.Kill()
		observeErr = <-exited
	}

	var cleanupErr error
	if observeErr == nil {
		// WNOWAIT leaves the exited leader as a zombie until Cmd.Wait below.
		cleanupErr = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(cleanupErr, syscall.ESRCH) {
			cleanupErr = nil
		}
	} else {
		// Do not address a bare PGID if we could not establish ownership through waitid.
		cmd.Process.Kill()
	}
	// Set only after Start: no exec context watcher can reap/kill concurrently.
	// WaitDelay now bounds inherited stdout/stderr pipes after the direct child is reaped.
	cmd.WaitDelay = 2 * time.Second
	waitErr := cmd.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if observeErr != nil {
		return fmt.Errorf("observe command exit: %w", observeErr)
	}
	if cleanupErr != nil {
		return fmt.Errorf("terminate command process group: %w", cleanupErr)
	}
	return waitErr
}

func waitForProcessExit(pid int) error {
	// Linux siginfo_t is 128 bytes; no fields are needed, only WNOWAIT's waitable state.
	const waitForPID = 1 // P_PID
	var info [16]uint64
	for {
		_, _, errno := syscall.Syscall6(syscall.SYS_WAITID, waitForPID, uintptr(pid),
			uintptr(unsafe.Pointer(&info[0])), syscall.WEXITED|syscall.WNOWAIT, 0, 0)
		if errno == syscall.EINTR {
			continue
		}
		if errno != 0 {
			return errno
		}
		return nil
	}
}
