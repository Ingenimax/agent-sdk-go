package agent

import (
	"context"

	"github.com/Ingenimax/agent-sdk-go/pkg/checkpoint"
	"github.com/Ingenimax/agent-sdk-go/pkg/interfaces"
)

// WithCheckpointStore configures a pluggable checkpoint store on the agent for
// failure recovery. When a checkpoint ID is attached to the run context via
// checkpoint.WithID, completed tool executions are persisted and replayed on
// restart.
func WithCheckpointStore(store checkpoint.Store) Option {
	return func(a *Agent) {
		a.checkpointStore = store
	}
}

// WithCheckpointAutoDelete controls whether checkpoints are automatically
// deleted when a run completes successfully. Defaults to false (checkpoints
// are marked completed and retained).
func WithCheckpointAutoDelete(autoDelete bool) Option {
	return func(a *Agent) {
		a.checkpointAutoDelete = autoDelete
	}
}

func (a *Agent) beginCheckpoint(ctx context.Context) (context.Context, bool, error) {
	if a.checkpointStore == nil {
		return ctx, false, nil
	}
	id, ok := checkpoint.GetID(ctx)
	if !ok {
		return ctx, false, nil
	}
	sess, resumed, err := checkpoint.OpenSession(ctx, a.checkpointStore, id, a.name)
	if err != nil {
		return ctx, false, err
	}
	return checkpoint.WithSession(ctx, sess), resumed, nil
}

func (a *Agent) completeCheckpoint(ctx context.Context) error {
	if a.checkpointStore == nil {
		return nil
	}
	sess, ok := checkpoint.SessionFromContext(ctx)
	if !ok {
		return nil
	}
	return sess.Complete(ctx, a.checkpointAutoDelete)
}

func (a *Agent) wrapToolsWithCheckpoint(toolSet []interfaces.Tool) []interfaces.Tool {
	if a.checkpointStore == nil {
		return toolSet
	}
	wrapped := make([]interfaces.Tool, len(toolSet))
	for i, t := range toolSet {
		wrapped[i] = &checkpointTool{inner: t}
	}
	return wrapped
}

// checkpointTool wraps an interfaces.Tool to record and replay completed tool
// executions using the checkpoint Session in ctx.
type checkpointTool struct {
	inner interfaces.Tool
}

func (t *checkpointTool) Name() string        { return t.inner.Name() }
func (t *checkpointTool) Description() string { return t.inner.Description() }
func (t *checkpointTool) Parameters() map[string]interfaces.ParameterSpec {
	return t.inner.Parameters()
}
func (t *checkpointTool) Unwrap() interfaces.Tool { return t.inner }

func (t *checkpointTool) DisplayName() string {
	displayName, _ := ForwardOptionalToolInterfaces(t.inner)
	return displayName
}

func (t *checkpointTool) Internal() bool {
	_, internal := ForwardOptionalToolInterfaces(t.inner)
	return internal
}

func (t *checkpointTool) Run(ctx context.Context, input string) (string, error) {
	return t.invoke(ctx, input, t.inner.Run)
}

func (t *checkpointTool) Execute(ctx context.Context, args string) (string, error) {
	return t.invoke(ctx, args, t.inner.Execute)
}

func (t *checkpointTool) invoke(ctx context.Context, input string, fn func(context.Context, string) (string, error)) (string, error) {
	sess, ok := checkpoint.SessionFromContext(ctx)
	if !ok {
		return fn(ctx, input)
	}

	occ, cached, hit := sess.NextCall(t.inner.Name(), input)
	if hit {
		return cached, nil
	}

	out, err := fn(ctx, input)
	if err != nil {
		return out, err
	}

	if saveErr := sess.RecordSuccess(ctx, t.inner.Name(), input, occ, out); saveErr != nil {
		return "", saveErr
	}
	return out, nil
}
