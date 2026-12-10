# Checkpointing & Failure Recovery

Checkpointing allows an agent to recover from mid-run failures (such as OOM kills, process restarts, or transient crashes) without re-executing tool calls that already succeeded.

## How It Works

When a `checkpoint.Store` is configured on an `Agent` and a checkpoint ID is attached to the run context via `checkpoint.WithID(ctx, id)`:

1. Each successful tool execution (`Execute` or `Run`) is persisted immediately to the `checkpoint.Store`.
2. If the process crashes mid-run (for example, on the 3rd of 5 tool calls), the completed results for tools 1 and 2 remain stored.
3. On restart with the same checkpoint ID, previously completed tool calls are replayed from the checkpoint without re-running the underlying tools, and execution continues from the remaining tools.
4. When the run completes successfully, the checkpoint is marked `completed` (or deleted if `WithCheckpointAutoDelete(true)` is set).

This works across all LLM providers (via `pkg/agent`'s tool pipeline) as well as `executionplan.Executor`.

## Quick Start

```go
package main

import (
	"context"
	"log"

	"github.com/Ingenimax/agent-sdk-go/pkg/agent"
	"github.com/Ingenimax/agent-sdk-go/pkg/checkpoint"
)

func main() {
	store, err := checkpoint.NewFileStore("./checkpoints")
	if err != nil {
		log.Fatal(err)
	}

	ag, err := agent.NewAgent(
		agent.WithLLM(myLLM),
		agent.WithTools(tool1, tool2, tool3),
		agent.WithRequirePlanApproval(false),
		agent.WithCheckpointStore(store),
	)
	if err != nil {
		log.Fatal(err)
	}

	// Attach a deterministic checkpoint ID for this job.
	// Re-running with the same ID after a crash resumes from saved tool results.
	ctx := checkpoint.WithID(context.Background(), "job-123")
	resp, err := ag.Run(ctx, "Run the workflow")
	if err != nil {
		log.Fatal(err)
	}
	log.Println(resp)
}
```

## Built-in Stores

- **`checkpoint.NewFileStore(dir)`**: Persists each checkpoint as a JSON file in `dir` using atomic write-and-rename (`os.CreateTemp` + `Sync` + `os.Rename`) so crashes mid-save do not corrupt existing state.
- **`checkpoint.NewMemoryStore()`**: Thread-safe in-memory store, useful for tests and single-process retries.

## Pluggable Custom Stores

Implement `checkpoint.Store` to back checkpoints with Redis, PostgreSQL, S3, or any other storage system:

```go
type Store interface {
	Load(ctx context.Context, id string) (*Checkpoint, error)
	Save(ctx context.Context, cp *Checkpoint) error
	Delete(ctx context.Context, id string) error
}
```

Return `checkpoint.ErrNotFound` from `Load` when no checkpoint exists for the given ID.

## Options

- `agent.WithCheckpointStore(store)` — Enables checkpointing for the agent.
- `agent.WithCheckpointAutoDelete(true)` — Automatically deletes the checkpoint when a run finishes successfully (defaults to `false`, retaining the checkpoint with status `completed`).
