package speech

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// Result is the outcome of a finished (or forcibly ended) one-off process.
type Result struct {
	ExitCode int
	Stdout   string
	Stderr   string
	TimedOut bool
	// Err is set when the process could not be started at all (no such
	// interpreter, not executable); the other fields are then empty.
	Err error
}

// Executor runs a one-off process to completion. The seam the tests replace, as
// TranscriptionServiceTest replaced ProcessExecutor.
type Executor interface {
	Exec(command, env []string, dir string, timeout time.Duration) Result
}

// ProcessExecutor runs a process with a hard timeout, capturing stdout and stderr
// separately (ProcessExecutor in the Java service). The child inherits this
// process's environment, so HF_HOME and the proxy settings reach it, and env on top.
type ProcessExecutor struct{}

// Exec runs command in dir with the additional env. On timeout the process is killed and TimedOut is set.
func (ProcessExecutor) Exec(command, env []string, dir string, timeout time.Duration) Result {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, command[0], command[1:]...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	// A process group of its own, killed whole on timeout: pip's children too.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	// A grandchild that keeps the pipes open must not hold Wait forever.
	cmd.WaitDelay = 10 * time.Second
	err := cmd.Run()
	if cmd.ProcessState == nil {
		if err == nil {
			err = errors.New("the process did not start")
		}
		return Result{ExitCode: -1, Err: err}
	}
	return Result{
		ExitCode: cmd.ProcessState.ExitCode(),
		Stdout:   stdout.String(),
		Stderr:   stderr.String(),
		TimedOut: errors.Is(ctx.Err(), context.DeadlineExceeded),
	}
}
