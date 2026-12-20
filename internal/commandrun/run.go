// Package commandrun connects supported process boundaries to an optional local recorder.
package commandrun

import (
	"context"
	"os/exec"
)

type recorderKey struct{}

// WithRecorder scopes a process recorder to one explicitly requested operation.
func WithRecorder(ctx context.Context, run func(context.Context, *exec.Cmd, func() error) error) context.Context {
	return context.WithValue(ctx, recorderKey{}, run)
}

func Run(ctx context.Context, cmd *exec.Cmd) error {
	err, _ := RunObserved(ctx, cmd)
	return err
}

// RunObserved reports the process context state at exit, before a recorder can
// spend time writing evidence.
func RunObserved(ctx context.Context, cmd *exec.Cmd) (err, contextErr error) {
	run := func() error {
		err := cmd.Run()
		contextErr = ctx.Err()
		return err
	}
	if record, ok := ctx.Value(recorderKey{}).(func(context.Context, *exec.Cmd, func() error) error); ok {
		err = record(ctx, cmd, run)
	} else {
		err = run()
	}
	return err, contextErr
}
