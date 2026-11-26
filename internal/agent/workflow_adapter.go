package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/tools"
	"github.com/keakon/chord/internal/workflow"
)

const workflowCancelTimeout = 10 * time.Second

// workflowExecutor adapts MainAgent to the workflow package's narrow Executor
// interface. It deliberately reuses the same resolution and admission paths as
// the Delegate tool so a workflow node cannot gain capabilities a plain
// delegation would not have.
type workflowExecutor struct {
	agent *MainAgent
}

func (e *workflowExecutor) ResolveAgentSnapshot(name string) (workflow.AgentCapture, error) {
	name = strings.TrimSpace(name)
	cfg, err := e.agent.resolveAgentDef(name)
	if err != nil {
		return workflow.AgentCapture{}, err
	}
	if !delegateAgentAvailable(e.agent.effectiveRuleset(), name) {
		return workflow.AgentCapture{}, fmt.Errorf("agent %q is denied by the delegate permission policy", name)
	}
	available := e.agent.availableSubAgentsForRuleset(e.agent.effectiveRuleset(), "")
	if !slices.ContainsFunc(available, func(ac *config.AgentConfig) bool { return ac.Name == name }) {
		return workflow.AgentCapture{}, fmt.Errorf("agent %q is not currently delegable", name)
	}
	source := "configured"
	if _, builtin := config.BuiltinAgentConfigs()[name]; builtin {
		source = "builtin"
	}
	// Fingerprint the definition fields a restoration must keep stable. A
	// same-named agent with different prompt, mode or permissions is a
	// different role and must not be swapped in silently.
	fingerprintInput := strings.Join([]string{
		cfg.Name,
		cfg.Mode,
		cfg.SystemPrompt,
		cfg.Prompt,
		cfg.PromptPreset,
		cfg.PromptAppend,
		strings.Join(cfg.ModelPools, ","),
		fmt.Sprint(cfg.Delegation.MaxChildren),
		fmt.Sprint(cfg.Delegation.MaxDepth),
	}, "\x00")
	sum := sha256.Sum256([]byte(fingerprintInput))
	return workflow.AgentCapture{
		Name:        name,
		Fingerprint: hex.EncodeToString(sum[:]),
		Source:      source,
	}, nil
}

func (e *workflowExecutor) FindTaskBySemanticKey(key string) (string, bool) {
	key = strings.TrimSpace(key)
	if key == "" {
		return "", false
	}
	e.agent.subs.mu.RLock()
	defer e.agent.subs.mu.RUnlock()
	for _, rec := range e.agent.subs.taskRecords {
		if rec != nil && strings.TrimSpace(rec.SemanticTaskKey) == key {
			return rec.TaskID, true
		}
	}
	return "", false
}

func (e *workflowExecutor) StartTask(ctx context.Context, req workflow.StartTaskRequest) (workflow.TaskHandle, error) {
	handle, err := e.agent.CreateSubAgent(ctx, tools.SubAgentRequest{
		Description:     req.Description,
		AgentType:       req.AgentType,
		SemanticTaskKey: req.SemanticKey,
		ResultSchema:    req.ResultSchema,
	})
	if err != nil {
		return workflow.TaskHandle{}, err
	}
	return workflow.TaskHandle{
		TaskID:  handle.TaskID,
		Status:  handle.Status,
		Message: handle.Message,
	}, nil
}

func (e *workflowExecutor) CancelTask(taskID, reason string) error {
	ctx, cancel := context.WithTimeout(context.Background(), workflowCancelTimeout)
	defer cancel()
	_, err := e.agent.CancelSubAgent(ctx, taskID, reason)
	return err
}
