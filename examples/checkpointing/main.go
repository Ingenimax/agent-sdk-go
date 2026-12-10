package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"sync/atomic"

	"github.com/Ingenimax/agent-sdk-go/pkg/agent"
	"github.com/Ingenimax/agent-sdk-go/pkg/checkpoint"
	"github.com/Ingenimax/agent-sdk-go/pkg/interfaces"
)

// simulatedTool tracks how many times Execute actually ran and can fail on a
// designated invocation to demonstrate crash recovery.
type simulatedTool struct {
	name      string
	calls     atomic.Int32
	failFirst bool
}

func (t *simulatedTool) Name() string        { return t.name }
func (t *simulatedTool) Description() string { return "Simulated tool for checkpointing demo" }
func (t *simulatedTool) Parameters() map[string]interfaces.ParameterSpec {
	return map[string]interfaces.ParameterSpec{}
}
func (t *simulatedTool) Run(ctx context.Context, input string) (string, error) {
	return t.Execute(ctx, input)
}
func (t *simulatedTool) Execute(_ context.Context, args string) (string, error) {
	n := t.calls.Add(1)
	if t.failFirst && n == 1 {
		return "", fmt.Errorf("%s failed on first attempt (simulated crash)", t.name)
	}
	return fmt.Sprintf("%s completed (exec #%d)", t.name, n), nil
}

// demoLLM invokes all provided tools sequentially.
type demoLLM struct{}

func (l *demoLLM) Name() string            { return "demo-llm" }
func (l *demoLLM) SupportsStreaming() bool { return false }
func (l *demoLLM) Generate(_ context.Context, prompt string, _ ...interfaces.GenerateOption) (string, error) {
	return prompt, nil
}
func (l *demoLLM) GenerateDetailed(ctx context.Context, prompt string, opts ...interfaces.GenerateOption) (*interfaces.LLMResponse, error) {
	out, err := l.Generate(ctx, prompt, opts...)
	return &interfaces.LLMResponse{Content: out}, err
}
func (l *demoLLM) GenerateWithTools(ctx context.Context, _ string, tools []interfaces.Tool, _ ...interfaces.GenerateOption) (string, error) {
	var last string
	for _, tool := range tools {
		out, err := tool.Execute(ctx, "{}")
		if err != nil {
			return "", err
		}
		last = out
	}
	return "Final result: " + last, nil
}
func (l *demoLLM) GenerateWithToolsDetailed(ctx context.Context, prompt string, tools []interfaces.Tool, opts ...interfaces.GenerateOption) (*interfaces.LLMResponse, error) {
	out, err := l.GenerateWithTools(ctx, prompt, tools, opts...)
	return &interfaces.LLMResponse{Content: out}, err
}

func main() {
	dir, err := os.MkdirTemp("", "checkpoint-example-*")
	if err != nil {
		log.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()

	store, err := checkpoint.NewFileStore(dir)
	if err != nil {
		log.Fatal(err)
	}

	t1 := &simulatedTool{name: "step_1_fetch"}
	t2 := &simulatedTool{name: "step_2_transform"}
	t3 := &simulatedTool{name: "step_3_upload", failFirst: true}
	t4 := &simulatedTool{name: "step_4_notify"}

	ctx := checkpoint.WithID(context.Background(), "demo-job-1")

	ag1, err := agent.NewAgent(
		agent.WithLLM(&demoLLM{}),
		agent.WithTools(t1, t2, t3, t4),
		agent.WithRequirePlanApproval(false),
		agent.WithCheckpointStore(store),
	)
	if err != nil {
		log.Fatal(err)
	}

	fmt.Println("=== Run 1 (crashes on step 3) ===")
	if _, err := ag1.Run(ctx, "execute pipeline"); err != nil {
		fmt.Printf("Run 1 error: %v\n", err)
	}
	fmt.Printf("Execution counts after Run 1: step1=%d step2=%d step3=%d step4=%d\n",
		t1.calls.Load(), t2.calls.Load(), t3.calls.Load(), t4.calls.Load())

	// Simulate process restart with a new Agent using the same FileStore and checkpoint ID.
	ag2, err := agent.NewAgent(
		agent.WithLLM(&demoLLM{}),
		agent.WithTools(t1, t2, t3, t4),
		agent.WithRequirePlanApproval(false),
		agent.WithCheckpointStore(store),
	)
	if err != nil {
		log.Fatal(err)
	}

	fmt.Println("\n=== Run 2 (resumes from checkpoint) ===")
	res, err := ag2.Run(ctx, "execute pipeline")
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(res)
	fmt.Printf("Execution counts after Run 2: step1=%d step2=%d step3=%d step4=%d\n",
		t1.calls.Load(), t2.calls.Load(), t3.calls.Load(), t4.calls.Load())
}
