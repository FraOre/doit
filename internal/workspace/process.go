package workspace

import (
	"context"

	"github.com/FraOre/doit/internal/process"
)

type gitProcessRunnerKey struct{}

// WithGitProcessRunner lets the controller record each Git subprocess under
// its durable operation. The workspace still owns the runner and its fence.
func WithGitProcessRunner(ctx context.Context, run func(context.Context, *process.Runner, string, process.Spec) (process.Result, error)) context.Context {
	return context.WithValue(ctx, gitProcessRunnerKey{}, run)
}

func runGitProcess(ctx context.Context, runner *process.Runner, command string, spec process.Spec) (process.Result, error) {
	if run, ok := ctx.Value(gitProcessRunnerKey{}).(func(context.Context, *process.Runner, string, process.Spec) (process.Result, error)); ok {
		return run(ctx, runner, command, spec)
	}
	return runner.Run(ctx, spec)
}
