package checkpoint

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func testStoreContract(t *testing.T, newStore func(t *testing.T) Store) {
	t.Helper()
	ctx := context.Background()
	store := newStore(t)

	if _, err := store.Load(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Load(missing) error = %v, want ErrNotFound", err)
	}

	cp := &Checkpoint{
		ID:        "org/user:run-1",
		AgentName: "worker",
		Status:    StatusInProgress,
		ToolRecords: []ToolRecord{
			{ToolName: "fetch", Input: `{"id":1}`, Occurrence: 0, Output: "ok"},
		},
	}
	if err := store.Save(ctx, cp); err != nil {
		t.Fatalf("Save() error = %v", err)
	}

	// Mutating original slice after Save must not affect stored state.
	cp.ToolRecords[0].Output = "mutated"

	loaded, err := store.Load(ctx, "org/user:run-1")
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if len(loaded.ToolRecords) != 1 || loaded.ToolRecords[0].Output != "ok" {
		t.Fatalf("loaded ToolRecords = %+v, want Output=ok", loaded.ToolRecords)
	}

	if err := store.Delete(ctx, "org/user:run-1"); err != nil {
		t.Fatalf("Delete() error = %v", err)
	}
	if err := store.Delete(ctx, "org/user:run-1"); err != nil {
		t.Fatalf("Delete(idempotent) error = %v", err)
	}
	if _, err := store.Load(ctx, "org/user:run-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Load after Delete error = %v, want ErrNotFound", err)
	}
}

func TestMemoryStore(t *testing.T) {
	testStoreContract(t, func(t *testing.T) Store {
		return NewMemoryStore()
	})
}

func TestFileStore(t *testing.T) {
	testStoreContract(t, func(t *testing.T) Store {
		s, err := NewFileStore(t.TempDir())
		if err != nil {
			t.Fatalf("NewFileStore() error = %v", err)
		}
		return s
	})

	// Verify persistence across separate FileStore instances (simulating restart)
	// and absence of leftover temp files.
	dir := t.TempDir()
	s1, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore() error = %v", err)
	}
	ctx := context.Background()
	if err := s1.Save(ctx, &Checkpoint{ID: "restart-id", Status: StatusInProgress}); err != nil {
		t.Fatalf("Save() error = %v", err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir() error = %v", err)
	}
	for _, e := range entries {
		if filepath.Ext(e.Name()) == ".tmp" {
			t.Fatalf("found leftover temp file %s", e.Name())
		}
	}

	s2, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore(reopen) error = %v", err)
	}
	loaded, err := s2.Load(ctx, "restart-id")
	if err != nil {
		t.Fatalf("Load(reopen) error = %v", err)
	}
	if loaded.ID != "restart-id" || loaded.Status != StatusInProgress {
		t.Fatalf("loaded = %+v, unexpected", loaded)
	}
}

func TestSessionOccurrencesAndNormalization(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()

	sess, resumed, err := OpenSession(ctx, store, "run-1", "agent-a")
	if err != nil {
		t.Fatalf("OpenSession() error = %v", err)
	}
	if resumed {
		t.Fatal("expected resumed=false on new session")
	}

	// Same tool + equivalent JSON called twice.
	occ0, _, hit := sess.NextCall("search", `{"a": 1, "b": 2}`)
	if hit || occ0 != 0 {
		t.Fatalf("call 0 = (%d, %v), want (0, false)", occ0, hit)
	}
	if err := sess.RecordSuccess(ctx, "search", `{"a": 1, "b": 2}`, occ0, "first"); err != nil {
		t.Fatalf("RecordSuccess(0) error = %v", err)
	}

	occ1, _, hit := sess.NextCall("search", `{"b":2,"a":1}`)
	if hit || occ1 != 1 {
		t.Fatalf("call 1 = (%d, %v), want (1, false)", occ1, hit)
	}
	if err := sess.RecordSuccess(ctx, "search", `{"b":2,"a":1}`, occ1, "second"); err != nil {
		t.Fatalf("RecordSuccess(1) error = %v", err)
	}

	// Simulate crash and resume.
	sess2, resumed2, err := OpenSession(ctx, store, "run-1", "agent-a")
	if err != nil {
		t.Fatalf("OpenSession(resume) error = %v", err)
	}
	if !resumed2 {
		t.Fatal("expected resumed=true on in-progress checkpoint")
	}

	if _, out, hit := sess2.NextCall("search", `{"b":2,"a":1}`); !hit || out != "first" {
		t.Fatalf("replay 0 = (%q, %v), want (first, true)", out, hit)
	}
	if _, out, hit := sess2.NextCall("search", `{"a":1,"b":2}`); !hit || out != "second" {
		t.Fatalf("replay 1 = (%q, %v), want (second, true)", out, hit)
	}
	if _, _, hit := sess2.NextCall("search", `{"a":1,"b":2}`); hit {
		t.Fatal("expected miss on 3rd unrecorded call")
	}

	// Complete and verify next OpenSession starts fresh.
	if err := sess2.Complete(ctx, false); err != nil {
		t.Fatalf("Complete() error = %v", err)
	}
	sess3, resumed3, err := OpenSession(ctx, store, "run-1", "agent-a")
	if err != nil {
		t.Fatalf("OpenSession(after complete) error = %v", err)
	}
	if resumed3 {
		t.Fatal("expected resumed=false after completed checkpoint")
	}
	if _, _, hit := sess3.NextCall("search", `{"a":1,"b":2}`); hit {
		t.Fatal("expected miss on fresh session after completion")
	}
}

func TestSessionConcurrentAccess(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()
	sess, _, err := OpenSession(ctx, store, "parallel-run", "agent")
	if err != nil {
		t.Fatalf("OpenSession() error = %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			in := fmt.Sprintf(`{"i":%d}`, i)
			occ, _, hit := sess.NextCall("worker", in)
			if hit {
				t.Errorf("unexpected hit for %d", i)
				return
			}
			if err := sess.RecordSuccess(ctx, "worker", in, occ, fmt.Sprintf("out-%d", i)); err != nil {
				t.Errorf("RecordSuccess(%d) error = %v", i, err)
			}
		}(i)
	}
	wg.Wait()

	cp, err := store.Load(ctx, "parallel-run")
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if len(cp.ToolRecords) != 16 {
		t.Fatalf("len(ToolRecords) = %d, want 16", len(cp.ToolRecords))
	}
}
