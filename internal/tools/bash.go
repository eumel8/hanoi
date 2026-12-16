// Package tools provides local Bash execution and bounded tool-result storage.
package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// RunBash executes a JSON-encoded command with the default tool deadline.
func RunBash(rawArgs string) (string, error) {
	return RunBashContext(context.Background(), rawArgs)
}

// RunBashContext executes a JSON-encoded command in the tool working directory.
func RunBashContext(ctx context.Context, rawArgs string) (string, error) {
	var args struct {
		Command string `json:"command"`
		Timeout int    `json:"timeout"`
	}
	if err := json.Unmarshal([]byte(rawArgs), &args); err != nil {
		return "", fmt.Errorf("decode bash arguments: %w", err)
	}
	if strings.TrimSpace(args.Command) == "" {
		return "", fmt.Errorf("bash command is empty")
	}
	if err := os.MkdirAll(WorkDir(), 0o700); err != nil {
		return "", fmt.Errorf("create tool working directory: %w", err)
	}
	if args.Timeout < 0 || args.Timeout > 600000 {
		return "", fmt.Errorf("bash timeout must be between 1 and 600000 milliseconds")
	}
	if args.Timeout == 0 {
		args.Timeout = 30000
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(args.Timeout)*time.Millisecond)
	defer cancel()
	// Login profiles may prompt, acquire locks or print unrelated output.
	cmd := exec.CommandContext(ctx, "bash", "-c", args.Command)
	configureBashProcess(cmd)
	cmd.WaitDelay = time.Second
	cmd.Dir = WorkDir()
	var capture outputCapture
	cmd.Stdout, cmd.Stderr = &capture, &capture
	err := cmd.Run()
	output, captureErr := capture.result()
	if captureErr != nil {
		return "", captureErr
	}
	if err != nil && ctx.Err() != nil {
		return output, fmt.Errorf("bash command stopped: %w", ctx.Err())
	}
	return output, err
}
