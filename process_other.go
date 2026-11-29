//go:build !linux

package main

import (
	"context"
	"os/exec"
	"time"
)

func runProcess(ctx context.Context, cmd *exec.Cmd) error {
	// CommandContext terminates only the direct process outside Linux Docker.
	cmd.WaitDelay = 2 * time.Second
	err := cmd.Run()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}
