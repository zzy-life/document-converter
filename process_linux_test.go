package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestLinuxCancellationKillsProcessGroup(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestLinuxProcessHelper$", "--", "spawn-child", pidFile)
	cmd.Env = append(os.Environ(), "DOCUMENT_CONVERTER_TEST_HELPER=1")
	output := &limitedBuffer{limit: 1024}
	cmd.Stdout = output
	cmd.Stderr = output
	done := make(chan error, 1)
	go func() { done <- runProcess(ctx, cmd) }()

	// Wait for the child to start before cancellation so this exercises a process tree.
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	var childPID int
waitForChild:
	for {
		select {
		case <-ticker.C:
			data, err := os.ReadFile(pidFile)
			if err != nil {
				continue
			}
			childPID, err = strconv.Atoi(string(data))
			if err == nil {
				break waitForChild
			}
		case err := <-done:
			t.Fatalf("parent exited before creating child: %v", err)
		case <-deadline.C:
			cancel()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("canceled parent did not exit")
			}
			t.Fatal("timed out waiting for child")
		}
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("canceled command unexpectedly succeeded")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancellation did not stop the process group")
	}
	deadline.Reset(2 * time.Second)
	for {
		if err := syscall.Kill(childPID, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
		// An orphan can briefly remain as a zombie pending init's reap; it is no longer running.
		status, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(childPID), "status"))
		if os.IsNotExist(err) || (err == nil && strings.Contains(string(status), "State:\tZ")) {
			return
		}
		select {
		case <-ticker.C:
		case <-deadline.C:
			t.Fatalf("child process %d survived cancellation: %s, %v", childPID, status, err)
		}
	}
}

func TestLinuxNormalExitCleansRemainingChildren(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestLinuxProcessHelper$", "--", "exit-with-child", pidFile)
	cmd.Env = append(os.Environ(), "DOCUMENT_CONVERTER_TEST_HELPER=1")
	output := &limitedBuffer{limit: 1024}
	cmd.Stdout = output
	cmd.Stderr = output
	if err := runProcess(ctx, cmd); err != nil {
		t.Fatalf("normal parent exit must clean descendants without failing conversion: %v", err)
	}
	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(string(data))
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		status, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "status"))
		if os.IsNotExist(err) || (err == nil && strings.Contains(string(status), "State:\tZ")) {
			return
		}
		select {
		case <-ticker.C:
		case <-deadline.C:
			t.Fatalf("child %d survived parent exit: %s, %v", pid, status, err)
		}
	}
}

func TestLinuxProcessHelper(t *testing.T) {
	if os.Getenv("DOCUMENT_CONVERTER_TEST_HELPER") != "1" {
		return
	}
	if len(os.Args) < 3 {
		return
	}
	mode := os.Args[len(os.Args)-2]
	if mode != "spawn-child" && mode != "exit-with-child" {
		return
	}
	child := exec.Command(os.Args[0], "-test.run=^TestCommandHelper$", "--", "wait")
	child.Env = os.Environ()
	child.Stdout = os.Stdout
	child.Stderr = os.Stderr
	if err := child.Start(); err != nil {
		os.Exit(2)
	}
	if err := os.WriteFile(os.Args[len(os.Args)-1], []byte(strconv.Itoa(child.Process.Pid)), 0600); err != nil {
		child.Process.Kill()
		child.Wait()
		os.Exit(2)
	}
	if mode == "exit-with-child" {
		os.Exit(0)
	}
	time.Sleep(30 * time.Second)
	child.Wait()
	os.Exit(0)
}
