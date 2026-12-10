package checkpoint

import (
	"context"
	"fmt"
	"sync"
)

// MemoryStore is a thread-safe in-memory checkpoint Store, useful for tests
// and single-process recovery.
type MemoryStore struct {
	mu          sync.RWMutex
	checkpoints map[string]*Checkpoint
}

// NewMemoryStore creates a new in-memory checkpoint store.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		checkpoints: make(map[string]*Checkpoint),
	}
}

// Load retrieves a checkpoint by ID or returns ErrNotFound.
func (s *MemoryStore) Load(_ context.Context, id string) (*Checkpoint, error) {
	if id == "" {
		return nil, fmt.Errorf("checkpoint ID cannot be empty")
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	cp, ok := s.checkpoints[id]
	if !ok {
		return nil, ErrNotFound
	}
	return cp.Clone(), nil
}

// Save stores a deep copy of the checkpoint.
func (s *MemoryStore) Save(_ context.Context, cp *Checkpoint) error {
	if cp == nil {
		return fmt.Errorf("checkpoint cannot be nil")
	}
	if cp.ID == "" {
		return fmt.Errorf("checkpoint ID cannot be empty")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	s.checkpoints[cp.ID] = cp.Clone()
	return nil
}

// Delete removes a checkpoint by ID.
func (s *MemoryStore) Delete(_ context.Context, id string) error {
	if id == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	delete(s.checkpoints, id)
	return nil
}
