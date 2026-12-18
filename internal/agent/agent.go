package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"time"
	"unicode/utf8"

	"github.com/arnarg/bodi/internal/llm"
)

// Request is one agent run.
type Request struct {
	Model    string
	System   string
	History  []llm.Message // conversation so far, oldest first
	Tools    Toolset
	Env      Env
	MaxSteps int // model calls; the last one is made without tools
}

// Result is the outcome of a run.
type Result struct {
	Reply      string
	Steps      int
	ToolCalls  int
	Transcript []llm.Message // everything after History: assistant turns and tool results
	Usage      llm.Usage
}

// Runner executes runs.
type Runner struct {
	Model       llm.Model
	ToolTimeout time.Duration // per tool call; default 60s
	MaxOutput   int           // bytes of tool output fed back; default 16 KiB
	Log         *slog.Logger
}

// ErrNoModel is returned when no LLM is configured.
var ErrNoModel = errors.New("agent: no language model configured")

// Run calls the model, executes the tool calls it asks for (only those in
// req.Tools), feeds the results back, and repeats until the model answers
// without tool calls or MaxSteps is used up. The final step offers no
// tools, so a run always ends with an answer.
func (r *Runner) Run(ctx context.Context, req Request) (Result, error) {
	if r.Model == nil {
		return Result{}, ErrNoModel
	}
	if req.MaxSteps < 1 {
		req.MaxSteps = 1
	}
	schemas := make([]llm.ToolSchema, 0, len(req.Tools.list))
	for _, t := range req.Tools.list {
		schemas = append(schemas, llm.ToolSchema{Name: wireName(t.Name), Description: t.Description, Parameters: t.Parameters})
	}
	msgs := append([]llm.Message{{Role: llm.RoleSystem, Content: req.System}}, req.History...)
	base := len(msgs)
	var res Result
	for step := 1; step <= req.MaxSteps; step++ {
		tools := schemas
		if step == req.MaxSteps {
			tools = nil
			if step > 1 {
				msgs = append(msgs, llm.Message{Role: llm.RoleSystem, Content: "Tool budget used up. Answer now with what you have."})
			}
		}
		resp, err := r.Model.Complete(ctx, req.Model, msgs, tools)
		if err != nil {
			res.Transcript = msgs[base:]
			return res, fmt.Errorf("model call %d: %w", step, err)
		}
		res.Steps = step
		res.Usage.TokensIn += resp.Usage.TokensIn
		res.Usage.TokensOut += resp.Usage.TokensOut
		msgs = append(msgs, llm.Message{Role: llm.RoleAssistant, Content: resp.Content, ToolCalls: resp.ToolCalls, Reasoning: resp.Reasoning})
		if len(resp.ToolCalls) == 0 || tools == nil {
			res.Reply = resp.Content
			break
		}
		for _, call := range resp.ToolCalls {
			res.ToolCalls++
			out := r.call(ctx, req, call)
			msgs = append(msgs, llm.Message{Role: llm.RoleTool, ToolCallID: call.ID, Content: out})
		}
	}
	res.Transcript = msgs[base:]
	return res, nil
}

// call runs one tool call and renders its result (or error) for the model.
// It never fails the run: errors, panics and timeouts become tool output
// the model can react to.
func (r *Runner) call(ctx context.Context, req Request, call llm.ToolCall) string {
	tool, ok := req.Tools.lookup(call.Name)
	if !ok {
		r.log().Warn("agent: model called a tool outside the profile's allowlist", "profile", req.Env.Profile, "tool", call.Name)
		return fmt.Sprintf("error: there is no tool named %q", call.Name)
	}
	args := json.RawMessage(call.Arguments)
	if len(args) == 0 {
		args = json.RawMessage(`{}`)
	}
	if !json.Valid(args) {
		return "error: arguments are not valid JSON"
	}
	timeout := r.ToolTimeout
	if timeout == 0 {
		timeout = time.Minute
	}
	tctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	start := time.Now()
	out, err := safeRun(tctx, tool, req.Env, args)
	r.log().Info("agent: tool call", "profile", req.Env.Profile, "tool", tool.Name, "mutates", tool.Mutates,
		"took", time.Since(start).Round(time.Millisecond), "err", err)
	if err != nil {
		return "error: " + err.Error()
	}
	return truncate(out, r.maxOutput())
}

func safeRun(ctx context.Context, t Tool, env Env, args json.RawMessage) (out string, err error) {
	defer func() {
		if p := recover(); p != nil {
			slog.Error("agent: tool panicked", "tool", t.Name, "panic", p, "stack", string(debug.Stack()))
			err = fmt.Errorf("internal error in %s", t.Name)
		}
	}()
	return t.Run(ctx, env, args)
}

func (r *Runner) maxOutput() int {
	if r.MaxOutput > 0 {
		return r.MaxOutput
	}
	return 16 << 10
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "\n… (truncated)"
}

func (r *Runner) log() *slog.Logger {
	if r.Log != nil {
		return r.Log
	}
	return slog.Default()
}

// Args decodes tool arguments into a struct, rejecting unknown fields.
func Args[T any](raw json.RawMessage) (T, error) {
	var v T
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&v); err != nil {
		return v, fmt.Errorf("bad arguments: %w", err)
	}
	return v, nil
}

// JSON renders a tool result as indented JSON.
func JSON(v any) (string, error) {
	b, err := json.MarshalIndent(v, "", " ")
	return string(b), err
}
