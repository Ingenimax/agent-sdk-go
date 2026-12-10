package agent

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/Ingenimax/agent-sdk-go/pkg/checkpoint"
	"github.com/Ingenimax/agent-sdk-go/pkg/executionplan"
	"github.com/Ingenimax/agent-sdk-go/pkg/interfaces"
	"github.com/Ingenimax/agent-sdk-go/pkg/memory"
	"github.com/Ingenimax/agent-sdk-go/pkg/multitenancy"
)

// countingTool records how many times Execute actually ran and can fail on a
// specific invocation number to simulate a crash/OOM mid-run.
type countingTool struct {
	name      string
	calls     atomic.Int32
	failUntil int32 // fail while call count <= failUntil
}

func (t *countingTool) Name() string        { return t.name }
func (t *countingTool) Description() string { return "counting test tool" }
func (t *countingTool) Parameters() map[string]interfaces.ParameterSpec {
	return map[string]interfaces.ParameterSpec{
		"step": {Type: "string", Description: "step", Required: false},
	}
}
func (t *countingTool) Run(ctx context.Context, input string) (string, error) {
	return t.Execute(ctx, input)
}
func (t *countingTool) Execute(_ context.Context, args string) (string, error) {
	n := t.calls.Add(1)
	if n <= t.failUntil {
		return "", fmt.Errorf("%s simulated crash on call %d", t.name, n)
	}
	return fmt.Sprintf("%s-result(%s)", t.name, args), nil
}

// sequentialToolLLM calls each provided tool in order during GenerateWithTools
// and aborts immediately if any tool returns an error (simulating process crash).
type sequentialToolLLM struct{}

func (l *sequentialToolLLM) Name() string            { return "seq-mock" }
func (l *sequentialToolLLM) SupportsStreaming() bool { return false }
func (l *sequentialToolLLM) Generate(_ context.Context, prompt string, _ ...interfaces.GenerateOption) (string, error) {
	return "ok:" + prompt, nil
}
func (l *sequentialToolLLM) GenerateDetailed(ctx context.Context, prompt string, opts ...interfaces.GenerateOption) (*interfaces.LLMResponse, error) {
	c, err := l.Generate(ctx, prompt, opts...)
	return &interfaces.LLMResponse{Content: c}, err
}
func (l *sequentialToolLLM) GenerateWithTools(ctx context.Context, _ string, tools []interfaces.Tool, _ ...interfaces.GenerateOption) (string, error) {
	var last string
	for i, tool := range tools {
		out, err := tool.Execute(ctx, fmt.Sprintf(`{"step":%d}`, i+1))
		if err != nil {
			return "", err
		}
		last = out
	}
	return "done:" + last, nil
}
func (l *sequentialToolLLM) GenerateWithToolsDetailed(ctx context.Context, prompt string, tools []interfaces.Tool, opts ...interfaces.GenerateOption) (*interfaces.LLMResponse, error) {
	c, err := l.GenerateWithTools(ctx, prompt, tools, opts...)
	return &interfaces.LLMResponse{Content: c}, err
}

func TestAgentCheckpointRecoveryFiveTools(t *testing.T) {
	store, err := checkpoint.NewFileStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewFileStore() error = %v", err)
	}

	t1 := &countingTool{name: "tool1"}
	t2 := &countingTool{name: "tool2"}
	t3 := &countingTool{name: "tool3", failUntil: 1} // crashes on first run, succeeds on restart
	t4 := &countingTool{name: "tool4"}
	t5 := &countingTool{name: "tool5"}
	allTools := []interfaces.Tool{t1, t2, t3, t4, t5}

	mem := memory.NewConversationBuffer()
	ctx := multitenancy.WithOrgID(context.Background(), "org-1")
	ctx = memory.WithConversationID(ctx, "conv-1")
	ctx = checkpoint.WithID(ctx, "job-5-tools")

	// Run 1: tools 1 & 2 succeed, tool 3 fails.
	agent1, err := NewAgent(
		WithLLM(&sequentialToolLLM{}),
		WithTools(allTools...),
		WithMemory(mem),
		WithRequirePlanApproval(false),
		WithCheckpointStore(store),
	)
	if err != nil {
		t.Fatalf("NewAgent(1) error = %v", err)
	}

	if _, err := agent1.Run(ctx, "run 5 tools"); err == nil {
		t.Fatal("expected Run 1 to fail on tool3")
	}

	if t1.calls.Load() != 1 || t2.calls.Load() != 1 || t3.calls.Load() != 1 || t4.calls.Load() != 0 || t5.calls.Load() != 0 {
		t.Fatalf("after Run 1 calls = [%d %d %d %d %d], want [1 1 1 0 0]",
			t1.calls.Load(), t2.calls.Load(), t3.calls.Load(), t4.calls.Load(), t5.calls.Load())
	}

	// Run 2: new Agent instance (simulating restart) with same checkpoint ID.
	agent2, err := NewAgent(
		WithLLM(&sequentialToolLLM{}),
		WithTools(allTools...),
		WithMemory(mem),
		WithRequirePlanApproval(false),
		WithCheckpointStore(store),
	)
	if err != nil {
		t.Fatalf("NewAgent(2) error = %v", err)
	}

	out, err := agent2.Run(ctx, "run 5 tools")
	if err != nil {
		t.Fatalf("Run 2 error = %v", err)
	}
	if out != `done:tool5-result({"step":5})` {
		t.Fatalf("Run 2 output = %q, want done:tool5-result({\"step\":5})", out)
	}

	// Tools 1 & 2 must NOT have been re-executed; tool 3 ran a 2nd time; tools 4 & 5 ran once.
	if t1.calls.Load() != 1 || t2.calls.Load() != 1 || t3.calls.Load() != 2 || t4.calls.Load() != 1 || t5.calls.Load() != 1 {
		t.Fatalf("after Run 2 calls = [%d %d %d %d %d], want [1 1 2 1 1]",
			t1.calls.Load(), t2.calls.Load(), t3.calls.Load(), t4.calls.Load(), t5.calls.Load())
	}

	// Verify memory did not get a duplicate user message on resume.
	msgs, err := mem.GetMessages(ctx)
	if err != nil {
		t.Fatalf("GetMessages() error = %v", err)
	}
	userCount := 0
	for _, m := range msgs {
		if m.Role == interfaces.MessageRoleUser {
			userCount++
		}
	}
	if userCount != 1 {
		t.Fatalf("user message count = %d, want 1 (no duplicate on resume)", userCount)
	}

	cp, err := store.Load(ctx, "job-5-tools")
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cp.Status != checkpoint.StatusCompleted {
		t.Fatalf("checkpoint status = %q, want completed", cp.Status)
	}
}

func TestAgentCheckpointAutoDelete(t *testing.T) {
	store := checkpoint.NewMemoryStore()
	t1 := &countingTool{name: "tool1"}

	agent, err := NewAgent(
		WithLLM(&sequentialToolLLM{}),
		WithTools(t1),
		WithRequirePlanApproval(false),
		WithCheckpointStore(store),
		WithCheckpointAutoDelete(true),
	)
	if err != nil {
		t.Fatalf("NewAgent() error = %v", err)
	}

	ctx := checkpoint.WithID(context.Background(), "ephemeral-job")
	if _, err := agent.Run(ctx, "go"); err != nil {
		t.Fatalf("Run() error = %v", err)
	}

	if _, err := store.Load(ctx, "ephemeral-job"); !errors.Is(err, checkpoint.ErrNotFound) {
		t.Fatalf("Load() error = %v, want ErrNotFound when AutoDelete=true", err)
	}
}

func TestAgentExecutionPlanCheckpointRecovery(t *testing.T) {
	store := checkpoint.NewMemoryStore()
	t1 := &countingTool{name: "step1"}
	t2 := &countingTool{name: "step2", failUntil: 1}
	t3 := &countingTool{name: "step3"}

	agent, err := NewAgent(
		WithLLM(&sequentialToolLLM{}),
		WithTools(t1, t2, t3),
		WithCheckpointStore(store),
	)
	if err != nil {
		t.Fatalf("NewAgent() error = %v", err)
	}

	plan := &executionplan.ExecutionPlan{
		TaskID:       "plan-1",
		UserApproved: true,
		Steps: []executionplan.ExecutionStep{
			{ToolName: "step1", Description: "first", Input: `{"a":1}`},
			{ToolName: "step2", Description: "second", Input: `{"a":2}`},
			{ToolName: "step3", Description: "third", Input: `{"a":3}`},
		},
	}

	ctx := checkpoint.WithID(context.Background(), "plan-cp-1")
	if _, err := agent.ApproveExecutionPlan(ctx, plan); err == nil {
		t.Fatal("expected first ApproveExecutionPlan to fail at step2")
	}
	if t1.calls.Load() != 1 || t2.calls.Load() != 1 || t3.calls.Load() != 0 {
		t.Fatalf("after failed plan calls = [%d %d %d], want [1 1 0]",
			t1.calls.Load(), t2.calls.Load(), t3.calls.Load())
	}

	if _, err := agent.ApproveExecutionPlan(ctx, plan); err != nil {
		t.Fatalf("resumed ApproveExecutionPlan error = %v", err)
	}
	if t1.calls.Load() != 1 || t2.calls.Load() != 2 || t3.calls.Load() != 1 {
		t.Fatalf("after resumed plan calls = [%d %d %d], want [1 2 1]",
			t1.calls.Load(), t2.calls.Load(), t3.calls.Load())
	}
}
