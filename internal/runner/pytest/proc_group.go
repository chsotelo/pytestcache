package pytest

import (
	"context"
	"errors"
	"os/exec"
	"syscall"
	"time"
)

const (
	groupStopGrace      = time.Second
	exitCodeInterrupted = 130
)

var errRunInterrupted = errors.New("interrupted: pytest run stopped, nothing cached")

func runInProcessGroup(ctx context.Context, cmd *exec.Cmd) error {
	waitFn, err := startInProcessGroup(ctx, cmd)
	if err != nil {
		return err
	}
	return waitFn()
}

func startInProcessGroup(ctx context.Context, cmd *exec.Cmd) (func() error, error) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	pgid := cmd.Process.Pid
	exited := make(chan struct{})
	go stopGroupOnCancel(ctx, pgid, exited)
	return func() error {
		err := cmd.Wait()
		close(exited)
		if ctx.Err() != nil {
			_ = syscall.Kill(-pgid, syscall.SIGKILL)
		}
		return err
	}, nil
}

func stopGroupOnCancel(ctx context.Context, pgid int, exited <-chan struct{}) {
	select {
	case <-exited:
		return
	case <-ctx.Done():
	}
	_ = syscall.Kill(-pgid, syscall.SIGTERM)
	grace := time.NewTimer(groupStopGrace)
	defer grace.Stop()
	select {
	case <-exited:
	case <-grace.C:
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
	}
}
