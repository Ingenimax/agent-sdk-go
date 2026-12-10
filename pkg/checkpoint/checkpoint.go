// Package checkpoint provides pluggable failure-recovery checkpointing for agent runs.
//
// When a checkpoint Store is configured on an Agent and a checkpoint ID is
// provided via context (WithID), completed tool executions are persisted
// immediately as they succeed. If the process crashes (for example, due to OOM)
// and restarts with the same checkpoint ID, previously completed tool calls
// are replayed from the checkpoint instead of being re-executed.
package checkpoint

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"
)

// ErrNotFound is returned by Store.Load when no checkpoint exists for an ID.
var ErrNotFound = errors.New("checkpoint not found")

// Status represents the lifecycle state of a checkpoint.
type Status string

const (
	// StatusInProgress means the run has started and may have partial tool results.
	StatusInProgress Status = "in_progress"
	// StatusCompleted means the run finished successfully.
	StatusCompleted Status = "completed"
)

// ToolRecord stores the result of a single completed tool invocation.
type ToolRecord struct {
	ToolName    string    `json:"tool_name"`
	Input       string    `json:"input"`
	Occurrence  int       `json:"occurrence"`
	Output      string    `json:"output"`
	CompletedAt time.Time `json:"completed_at"`
}

// Checkpoint holds the persisted recovery state for a single agent run.
type Checkpoint struct {
	ID          string       `json:"id"`
	AgentName   string       `json:"agent_name,omitempty"`
	Status      Status       `json:"status"`
	ToolRecords []ToolRecord `json:"tool_records,omitempty"`
	CreatedAt   time.Time    `json:"created_at"`
	UpdatedAt   time.Time    `json:"updated_at"`
}

// Clone returns a deep copy of the checkpoint.
func (c *Checkpoint) Clone() *Checkpoint {
	if c == nil {
		return nil
	}
	cp := *c
	if c.ToolRecords != nil {
		cp.ToolRecords = make([]ToolRecord, len(c.ToolRecords))
		copy(cp.ToolRecords, c.ToolRecords)
	}
	return &cp
}

// Store defines the pluggable persistence backend for checkpoints.
type Store interface {
	// Load retrieves a checkpoint by ID, or returns ErrNotFound if absent.
	Load(ctx context.Context, id string) (*Checkpoint, error)

	// Save persists the checkpoint state atomically.
	Save(ctx context.Context, cp *Checkpoint) error

	// Delete removes a checkpoint by ID. Deleting a non-existent ID is not an error.
	Delete(ctx context.Context, id string) error
}

type idContextKey struct{}
type sessionContextKey struct{}

// WithID attaches a checkpoint ID to the context so an Agent configured with a
// checkpoint Store will record and resume progress under that ID.
func WithID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, idContextKey{}, id)
}

// GetID retrieves the checkpoint ID from the context, if any.
func GetID(ctx context.Context) (string, bool) {
	id, ok := ctx.Value(idContextKey{}).(string)
	return id, ok && id != ""
}

// WithSession attaches an active checkpoint Session to the context.
func WithSession(ctx context.Context, s *Session) context.Context {
	return context.WithValue(ctx, sessionContextKey{}, s)
}

// SessionFromContext retrieves the active checkpoint Session from the context.
func SessionFromContext(ctx context.Context) (*Session, bool) {
	s, ok := ctx.Value(sessionContextKey{}).(*Session)
	return s, ok && s != nil
}

// Session coordinates thread-safe lookup and persistence of tool calls for
// a single active agent run.
type Session struct {
	store      Store
	mu         sync.Mutex
	cp         *Checkpoint
	resumed    bool
	callCounts map[string]int
	lookup     map[string]string
}

// OpenSession loads an existing checkpoint for id if present, or initializes a
// new in-progress checkpoint. It returns the session and whether an existing
// in-progress checkpoint was resumed.
func OpenSession(ctx context.Context, store Store, id, agentName string) (*Session, bool, error) {
	if store == nil || id == "" {
		return nil, false, nil
	}

	cp, err := store.Load(ctx, id)
	resumed := false
	if err != nil {
		if !errors.Is(err, ErrNotFound) {
			return nil, false, fmt.Errorf("failed to load checkpoint %q: %w", id, err)
		}
		now := time.Now().UTC()
		cp = &Checkpoint{
			ID:        id,
			AgentName: agentName,
			Status:    StatusInProgress,
			CreatedAt: now,
			UpdatedAt: now,
		}
		if err := store.Save(ctx, cp.Clone()); err != nil {
			return nil, false, fmt.Errorf("failed to initialize checkpoint %q: %w", id, err)
		}
	} else {
		// If the previous run completed, start a fresh checkpoint for this ID.
		if cp.Status == StatusCompleted {
			now := time.Now().UTC()
			cp = &Checkpoint{
				ID:        id,
				AgentName: agentName,
				Status:    StatusInProgress,
				CreatedAt: now,
				UpdatedAt: now,
			}
			if err := store.Save(ctx, cp.Clone()); err != nil {
				return nil, false, fmt.Errorf("failed to reset completed checkpoint %q: %w", id, err)
			}
		} else {
			resumed = true
		}
	}

	lookup := make(map[string]string, len(cp.ToolRecords))
	for _, rec := range cp.ToolRecords {
		lookup[recordKey(rec.ToolName, rec.Input, rec.Occurrence)] = rec.Output
	}

	return &Session{
		store:      store,
		cp:         cp,
		resumed:    resumed,
		callCounts: make(map[string]int),
		lookup:     lookup,
	}, resumed, nil
}

// Resumed reports whether this session resumed an existing in-progress checkpoint.
func (s *Session) Resumed() bool {
	if s == nil {
		return false
	}
	return s.resumed
}

// NextCall claims the next occurrence index for (toolName, input) and checks
// whether a completed result already exists in the checkpoint.
func (s *Session) NextCall(toolName, input string) (occurrence int, cachedOutput string, hit bool) {
	norm := normalizeInput(input)
	base := toolName + "\x00" + norm

	s.mu.Lock()
	defer s.mu.Unlock()

	occurrence = s.callCounts[base]
	s.callCounts[base] = occurrence + 1

	out, ok := s.lookup[recordKey(toolName, norm, occurrence)]
	return occurrence, out, ok
}

// RecordSuccess persists a completed tool execution to the checkpoint store.
func (s *Session) RecordSuccess(ctx context.Context, toolName, input string, occurrence int, output string) error {
	norm := normalizeInput(input)
	now := time.Now().UTC()

	s.mu.Lock()
	rec := ToolRecord{
		ToolName:    toolName,
		Input:       norm,
		Occurrence:  occurrence,
		Output:      output,
		CompletedAt: now,
	}
	s.cp.ToolRecords = append(s.cp.ToolRecords, rec)
	s.cp.UpdatedAt = now
	s.lookup[recordKey(toolName, norm, occurrence)] = output
	snapshot := s.cp.Clone()
	s.mu.Unlock()

	if err := s.store.Save(ctx, snapshot); err != nil {
		return fmt.Errorf("failed to save checkpoint %q: %w", snapshot.ID, err)
	}
	return nil
}

// Complete marks the checkpoint as completed (or deletes it if autoDelete is true).
func (s *Session) Complete(ctx context.Context, autoDelete bool) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	id := s.cp.ID
	if autoDelete {
		s.mu.Unlock()
		return s.store.Delete(ctx, id)
	}
	s.cp.Status = StatusCompleted
	s.cp.UpdatedAt = time.Now().UTC()
	snapshot := s.cp.Clone()
	s.mu.Unlock()

	return s.store.Save(ctx, snapshot)
}

func recordKey(toolName, normalizedInput string, occurrence int) string {
	return fmt.Sprintf("%s\x00%s\x00%d", toolName, normalizedInput, occurrence)
}

func normalizeInput(input string) string {
	if input == "" {
		return ""
	}
	var v any
	if err := json.Unmarshal([]byte(input), &v); err != nil {
		return input
	}
	b, err := json.Marshal(v)
	if err != nil {
		return input
	}
	return string(b)
}
