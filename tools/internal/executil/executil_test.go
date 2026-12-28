package executil

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestRunExecTimeoutPreservesDeadlineExceeded(t *testing.T) {
	res := RunExec("", "sleep", []string{"5"}, nil, 100*time.Millisecond)
	if !errors.Is(res.Err, context.DeadlineExceeded) {
		t.Fatalf("RunExec timeout Err = %v (exit=%d), want context.DeadlineExceeded", res.Err, res.ExitCode)
	}
	if res.ExitCode != -1 {
		t.Fatalf("RunExec timeout ExitCode = %d, want -1", res.ExitCode)
	}
}
