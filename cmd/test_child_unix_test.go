//go:build !windows

package cmd

import (
	"context"
	"os/exec"
	"testing"
	"time"
)

// The nested sleep inherits stdout. If cancellation only kills the shell,
// Output's copy goroutine waits for the remaining writer until WaitDelay.
func TestRunCancelsShellChildren(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, "sh", "-c", "sleep 10 & echo ready; wait")
	child.Stdout = cancelOnWrite{cancel}
	child.WaitDelay = 3 * time.Second
	start := time.Now()
	err := runTestChild(child)
	if err == nil || ctx.Err() != context.Canceled || time.Since(start) > 2*time.Second {
		t.Fatalf("child group did not exit on cancellation: %v, %v", err, ctx.Err())
	}
}

type cancelOnWrite struct{ cancel context.CancelFunc }

func (w cancelOnWrite) Write(p []byte) (int, error) { w.cancel(); return len(p), nil }
