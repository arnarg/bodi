package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/arnarg/bodi/internal/chat/signalcli"
	"github.com/arnarg/bodi/internal/config"
	"github.com/arnarg/bodi/internal/module"
)

func writeJSON(w io.Writer, v any) { _ = json.NewEncoder(w).Encode(v) }

// Check probes every external dependency without changing anything. For
// signal it runs a one-shot signal-cli command, so stop `serve` first: two
// processes must never use the same signal-cli data directory.
func (a *App) Check(ctx context.Context) []module.Check {
	var out []module.Check
	add := func(name string, err error, info string) {
		c := module.Check{Name: name, OK: err == nil, Info: info}
		if err != nil {
			c.Info = err.Error()
		}
		out = append(out, c)
	}
	if a.LLM == nil {
		out = append(out, module.Check{Name: "llm", Skip: true, Info: config.LLMAPIKeyEnv + " is not set"})
	} else {
		// A live probe would cost money; only the configuration is checked.
		add("llm", nil, a.Cfg.LLM.API+" at "+a.Cfg.LLM.BaseURL)
		for _, p := range a.Router.Profiles() {
			var err error
			if p.Model == "" {
				err = fmt.Errorf("no model (set llm.model or the profile's model)")
			}
			add("profile "+p.Name+" model", err, p.Model)
		}
	}
	if t := a.Cfg.LLM.Transcribe; t.Model == "" {
		out = append(out, module.Check{Name: "transcribe", Skip: true, Info: "llm.transcribe.model is not set"})
	} else if a.Bot.Transcriber == nil {
		out = append(out, module.Check{Name: "transcribe", Skip: true, Info: a.Cfg.LLM.TranscribeAPIKeyEnv() + " is not set"})
	} else {
		info := t.Model + " at " + a.Cfg.LLM.TranscribeURL() + ", " + t.Upload + " upload"
		if _, err := config.Secret(a.Cfg.LLM.TranscribeAPIKeyEnv()); err != nil {
			info += ", no API key"
		}
		out = append(out, module.Check{Name: "transcribe", OK: true, Info: info})
	}
	for _, p := range a.Router.Profiles() {
		out = append(out, module.Check{Name: "profile " + p.Name + " tools", OK: true, Info: strings.Join(p.Tools.Names(), ", ")})
	}
	for _, m := range a.Modules {
		if c, ok := m.(module.Checker); ok {
			out = append(out, c.Check(ctx)...)
		}
	}
	if t, ok := a.Transport.(*signalcli.Transport); ok {
		out = append(out, a.checkSignal(ctx, t)...)
	} else {
		out = append(out, module.Check{Name: "signal", Skip: true, Info: "chat.transport is " + a.Cfg.Chat.Transport})
	}
	return out
}

func (a *App) checkSignal(ctx context.Context, t *signalcli.Transport) []module.Check {
	var out []module.Check
	groups, err := t.ListGroupsOnce(ctx)
	if err != nil {
		return append(out, module.Check{Name: "signal-cli", Info: err.Error()})
	}
	out = append(out, module.Check{Name: "signal-cli", OK: true, Info: strings.Join(t.Argv(), " ")})
	byID := map[string]signalcli.Group{}
	for _, g := range groups {
		byID[g.ID] = g
	}
	for _, id := range a.Cfg.GroupIDs() {
		g, ok := byID[id]
		c := module.Check{Name: "signal group " + id, OK: ok && g.IsMember, Info: g.Name}
		if !c.OK {
			c.Info = fmt.Sprintf("bot is not a member (%d groups known)", len(groups))
		}
		out = append(out, c)
	}
	for _, g := range groups {
		if g.IsMember && !slices.Contains(a.Cfg.GroupIDs(), g.ID) {
			out = append(out, module.Check{Name: "signal group " + g.ID, Skip: true, Info: g.Name + " (member, but not bound to a profile)"})
		}
	}
	return out
}

// Tools describes every profile's routing and tools, for `bodi tools`.
func (a *App) Tools() string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "registered tools: %s\n", strings.Join(a.Registry.Names(), ", "))
	for _, p := range a.Router.Profiles() {
		fmt.Fprintf(&sb, "\nprofile %s (model %q, reply %s)\n", p.Name, p.Model, p.Reply)
		for _, pc := range a.Cfg.Profiles {
			if pc.Name == p.Name {
				fmt.Fprintf(&sb, "  conversations: %s\n", strings.Join(pc.Conversations, ", "))
			}
		}
		for _, t := range p.Tools.Tools() {
			mark := " "
			if t.Mutates {
				mark = "✎"
			}
			fmt.Fprintf(&sb, "  %s %-24s %s\n", mark, t.Name, t.Description)
		}
	}
	return sb.String()
}

// RunJob runs one scheduled job now.
func (a *App) RunJob(ctx context.Context, name string) error { return a.Scheduler.RunNow(ctx, name) }
