package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

const (
	DefaultMaxStdoutBytes = 1024 * 1024
	DefaultMaxStderrBytes = 256 * 1024

	defaultTimeout = 15 * time.Second
	maxTimeout     = 10 * time.Minute
	// killWaitDelay bounds how long Run waits for output pipes after the tool
	// process exits or is killed. A grandchild that inherited stdout would
	// otherwise block Run forever, past the tool timeout.
	killWaitDelay = 500 * time.Millisecond
)

type CommandSpec struct {
	Path string
	Args []string
}

type Runner struct {
	commands       map[string]CommandSpec
	maxStdoutBytes int
	maxStderrBytes int
}

func NewRunner(commands map[string]CommandSpec) *Runner {
	return NewRunnerWithLimits(commands, DefaultMaxStdoutBytes, DefaultMaxStderrBytes)
}

func NewRunnerWithLimits(commands map[string]CommandSpec, maxStdoutBytes, maxStderrBytes int) *Runner {
	copied := make(map[string]CommandSpec, len(commands))
	for k, v := range commands {
		copied[k] = v
	}
	if maxStdoutBytes <= 0 {
		maxStdoutBytes = DefaultMaxStdoutBytes
	}
	if maxStderrBytes <= 0 {
		maxStderrBytes = DefaultMaxStderrBytes
	}
	return &Runner{
		commands:       copied,
		maxStdoutBytes: maxStdoutBytes,
		maxStderrBytes: maxStderrBytes,
	}
}

// HasTools reports whether at least one tool executable is configured.
func (r *Runner) HasTools() bool {
	if r == nil {
		return false
	}
	for _, spec := range r.commands {
		if spec.Path != "" {
			return true
		}
	}
	return false
}

// HasTool reports whether a specific tool executable is configured.
func (r *Runner) HasTool(name string) bool {
	if r == nil {
		return false
	}
	spec, ok := r.commands[name]
	return ok && spec.Path != ""
}

func (r *Runner) Run(ctx context.Context, req Request) Response {
	if r == nil {
		return FailureFromError(req.CallID, ErrorTypeExec, "tool executable not configured")
	}
	if err := req.Validate(); err != nil {
		return FailureFromError(req.CallID, ErrorTypeSchema, err.Error())
	}

	spec, ok := r.commands[req.Tool]
	if !ok || spec.Path == "" {
		return FailureFromError(req.CallID, ErrorTypeExec, "tool executable not configured")
	}

	timeout := defaultTimeout
	if req.TimeoutMS > 0 {
		// Compare in milliseconds first: the Duration product can overflow.
		if req.TimeoutMS >= int(maxTimeout/time.Millisecond) {
			timeout = maxTimeout
		} else {
			timeout = time.Duration(req.TimeoutMS) * time.Millisecond
		}
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	input, marshalErr := json.Marshal(req)
	if marshalErr != nil {
		return FailureFromError(req.CallID, ErrorTypeSchema, fmt.Sprintf("request json encode failed: %v", marshalErr))
	}
	cmd := exec.CommandContext(runCtx, spec.Path, spec.Args...)
	cmd.Stdin = bytes.NewReader(input)
	cmd.WaitDelay = killWaitDelay

	stdout := newCappedBuffer(r.maxStdoutBytes)
	stderr := newCappedBuffer(r.maxStderrBytes)
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	err := cmd.Run()
	if runCtx.Err() != nil && errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		return FailureFromError(req.CallID, ErrorTypeTimeout, "tool execution timed out")
	}
	if stdout.Truncated() {
		return FailureFromError(req.CallID, ErrorTypeSchema, fmt.Sprintf("tool stdout exceeded %d bytes limit", r.maxStdoutBytes))
	}
	if err != nil {
		msg := "tool subprocess failed"
		trimmed := strings.TrimSpace(stderr.String())
		if trimmed != "" {
			msg = fmt.Sprintf("%s: %s", msg, trimmed)
		}
		if stderr.Truncated() {
			msg = fmt.Sprintf("%s [stderr truncated at %d bytes]", msg, r.maxStderrBytes)
		}
		return FailureFromError(req.CallID, ErrorTypeExec, msg)
	}

	resp, decodeErr := DecodeAndNormalizeResponse(stdout.Bytes(), req)
	if decodeErr != nil {
		return FailureFromError(req.CallID, ErrorTypeSchema, decodeErr.Error())
	}
	return resp
}

func FailureFromError(callID, typ, message string) Response {
	if callID == "" {
		callID = "unknown"
	}
	switch typ {
	case ErrorTypeTimeout, ErrorTypeExec, ErrorTypeSchema, ErrorTypeTool:
	default:
		typ = ErrorTypeTool
	}
	if message == "" {
		message = "tool execution failed"
	}
	return Response{
		OK:     false,
		CallID: callID,
		Error: &NormalizedError{
			Type:    typ,
			Message: message,
		},
	}
}

func DecodeAndNormalizeResponse(raw []byte, req Request) (Response, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return Response{}, fmt.Errorf("%w: invalid json: %v", ErrInvalidResponse, err)
	}

	var resp Response
	if v, ok := top["ok"]; ok {
		if err := json.Unmarshal(v, &resp.OK); err != nil {
			return Response{}, fmt.Errorf("%w: ok must be boolean", ErrInvalidResponse)
		}
	} else {
		return Response{}, fmt.Errorf("%w: missing ok", ErrInvalidResponse)
	}

	if v, ok := top["call_id"]; ok {
		if err := json.Unmarshal(v, &resp.CallID); err != nil || resp.CallID == "" {
			return Response{}, fmt.Errorf("%w: invalid call_id", ErrInvalidResponse)
		}
	} else {
		return Response{}, fmt.Errorf("%w: missing call_id", ErrInvalidResponse)
	}

	if resp.OK {
		if _, ok := top["result"]; !ok {
			return Response{}, fmt.Errorf("%w: success response missing result", ErrInvalidResponse)
		}
		if _, ok := top["summary"]; !ok {
			return Response{}, fmt.Errorf("%w: success response missing summary", ErrInvalidResponse)
		}
		if _, ok := top["artifacts"]; !ok {
			return Response{}, fmt.Errorf("%w: success response missing artifacts", ErrInvalidResponse)
		}
		if err := json.Unmarshal(top["result"], &resp.Result); err != nil {
			return Response{}, fmt.Errorf("%w: invalid result", ErrInvalidResponse)
		}
		if err := json.Unmarshal(top["summary"], &resp.Summary); err != nil {
			return Response{}, fmt.Errorf("%w: invalid summary", ErrInvalidResponse)
		}
		if err := json.Unmarshal(top["artifacts"], &resp.Artifacts); err != nil {
			return Response{}, fmt.Errorf("%w: invalid artifacts", ErrInvalidResponse)
		}
	} else {
		errField, ok := top["error"]
		if !ok {
			return Response{}, fmt.Errorf("%w: failure response missing error", ErrInvalidResponse)
		}
		var te NormalizedError
		if err := json.Unmarshal(errField, &te); err != nil {
			return Response{}, fmt.Errorf("%w: invalid error field", ErrInvalidResponse)
		}
		if err := te.Validate(); err != nil {
			te.Type = ErrorTypeTool
			if te.Message == "" {
				te.Message = "tool reported failure"
			}
		}
		resp.Error = &te
	}

	if err := resp.ValidateAgainstRequest(req); err != nil {
		return Response{}, err
	}
	return resp, nil
}
