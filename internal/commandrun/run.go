// Package commandrun connects supported process boundaries to an optional local recorder.
package commandrun

import (
	"context"
	"os/exec"
)

type recorderKey struct{}

// WithRecorder scopes a process recorder to one explicitly requested operation.
func WithRecorder(ctx context.Context, run func(context.Context, *exec.Cmd) error) context.Context {
	return context.WithValue(ctx, recorderKey{}, run)
}

func Run(ctx context.Context, cmd *exec.Cmd) error {
	if record, ok := ctx.Value(recorderKey{}).(func(context.Context, *exec.Cmd) error); ok {
		return record(ctx, cmd)
	}
	return cmd.Run()
}
