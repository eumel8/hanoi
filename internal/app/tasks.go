package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

type taskUpdate struct {
	ID, Description, Status, Reason string
}

func taskTool() tool {
	return tool{Type: "function", Function: toolFunction{
		Name:        "task",
		Description: "Delegate an independent, bounded investigation to a subagent. Multiple task calls in one response run concurrently (up to 4). Each subagent has its own conversation and tools, shares the workspace and must return a concise result. Do not delegate work that depends on another task's output. Subagents cannot spawn further subagents.",
		Parameters: map[string]any{"type": "object", "properties": map[string]any{
			"description": map[string]any{"type": "string", "description": "Short task label for the UI."},
			"prompt":      map[string]any{"type": "string", "description": "Self-contained instructions and expected result for the subagent."},
		}, "required": []string{"description", "prompt"}, "additionalProperties": false},
	}}
}

func (cfg config) taskTimeout() time.Duration {
	ms := cfg.SelectedModel().Timeout
	if ms <= 0 {
		ms = cfg.Providers[cfg.Provider].Options.Timeout
	}
	if ms <= 0 || int64(ms) > int64((1<<63-1)/time.Millisecond) {
		return 5 * time.Minute
	}
	return time.Duration(ms) * time.Millisecond
}

func runTask(cfg config, call toolCall) (text string, err error) {
	var args struct {
		Description string `json:"description"`
		Prompt      string `json:"prompt"`
	}
	if cfg.OnTask != nil {
		defer func() {
			update := taskUpdate{ID: call.ID, Description: args.Description, Status: "done"}
			if update.Description == "" {
				update.Description = call.ID
			}
			if err != nil {
				update.Status, update.Reason = "failed", err.Error()
				if errors.Is(err, context.DeadlineExceeded) {
					update.Status = "timeout"
				} else if errors.Is(err, context.Canceled) {
					update.Status = "cancelled"
				}
			}
			cfg.OnTask(update)
		}()
	}
	if err := json.Unmarshal([]byte(call.Function.Arguments), &args); err != nil {
		return "", fmt.Errorf("decode task: %w", err)
	}
	args.Description = strings.TrimSpace(args.Description)
	args.Prompt = strings.TrimSpace(args.Prompt)
	if args.Description == "" || args.Prompt == "" {
		return "", fmt.Errorf("task requires description and prompt")
	}
	if cfg.Subagent {
		return "", fmt.Errorf("subagents cannot start other subagents")
	}
	if cfg.OnTask != nil {
		cfg.OnTask(taskUpdate{ID: call.ID, Description: args.Description, Status: "running"})
	}
	child := cfg
	child.Subagent = true
	child.OnStatus = nil // Child status must not overwrite the parent's tool status.
	child.OnTrace = nil  // Keep child trace events out of the parent's live timeline.
	// Each child has its own trace run; all runs share the recorder safely.
	child.traceRun = nil
	budget := cfg.taskTimeout()
	ctx, cancel := context.WithTimeout(cfg.context(), budget)
	defer cancel()
	child.Context = ctx
	text, err = sendChat(child, []message{{Role: "user", Content: args.Prompt}}, false)
	if err != nil {
		if parentErr := cfg.context().Err(); parentErr != nil {
			return text, parentErr
		}
		if ctx.Err() == context.DeadlineExceeded {
			return text, fmt.Errorf("subagent timed out after %s: %w", budget, ctx.Err())
		}
	}
	return text, err
}

func executeParallelTasks(calls []toolCall, cfg config) ([]message, error) {
	results := make([]message, len(calls))
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	var firstErr error
	var mu sync.Mutex
	// The CLI accumulates usage directly; callbacks also run on worker goroutines.
	if report := cfg.OnUsage; report != nil {
		cfg.OnUsage = func(e usageEvent) {
			mu.Lock()
			defer mu.Unlock()
			report(e)
		}
	}
	if report := cfg.OnTask; report != nil {
		cfg.OnTask = func(e taskUpdate) {
			mu.Lock()
			defer mu.Unlock()
			report(e)
		}
	}
	for i, call := range calls {
		if cfg.OnTask != nil {
			var args struct {
				Description string `json:"description"`
			}
			_ = json.Unmarshal([]byte(call.Function.Arguments), &args)
			cfg.OnTask(taskUpdate{ID: call.ID, Description: args.Description, Status: "queued"})
		}
		wg.Add(1)
		go func(i int, call toolCall) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-cfg.context().Done():
			}
			messages, err := executeToolCalls([]toolCall{call}, cfg)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				firstErr = err
			} else {
				results[i] = messages[0]
			}
		}(i, call)
	}
	wg.Wait()
	if err := cfg.context().Err(); err != nil {
		return nil, err
	}
	if firstErr != nil {
		return nil, firstErr
	}
	return results, nil
}
