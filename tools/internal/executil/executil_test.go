package executil

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"
)

func TestExecutilSleepHelper(t *testing.T) {
	if os.Getenv("GO_WANT_EXECUTIL_SLEEP_HELPER") != "1" {
		return
	}
	time.Sleep(5 * time.Second)
}

func TestRunExecTimeoutPreservesDeadlineExceeded(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	res := RunExec("", exe, []string{"-test.run=^TestExecutilSleepHelper$"}, map[string]string{
		"GO_WANT_EXECUTIL_SLEEP_HELPER": "1",
	}, 150*time.Millisecond)
	if !errors.Is(res.Err, context.DeadlineExceeded) {
		t.Fatalf("RunExec timeout Err = %v (exit=%d), want context.DeadlineExceeded", res.Err, res.ExitCode)
	}
	if res.ExitCode != -1 {
		t.Fatalf("RunExec timeout ExitCode = %d, want -1", res.ExitCode)
	}
}
