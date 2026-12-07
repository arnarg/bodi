// Package agent is the tool-using LLM loop shared by every profile, plus
// the tool registry and the per-profile allowlist (docs/design.md §7).
//
// The allowlist is enforced here, in code: a profile's Toolset is fixed
// at startup, the model is only ever shown the schemas in it, and a call
// naming anything else is answered with an error and never executed.
package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/arnarg/bodi/internal/chat"
	"github.com/arnarg/bodi/internal/domain"
)

// Env is what a tool knows about the run it's called from. Tools must use
// Env.Person for anything person-scoped: it's the resolved sender, never
// something the model can choose.
type Env struct {
	Profile      string
	Conversation chat.Conversation
	Person       domain.Person
	Now          time.Time
	Location     *time.Location
}

// Tool is one function the model may call.
type Tool struct {
	// Name is "<module>.<tool>", lower snake case.
	Name        string
	Description string
	// Parameters is a JSON Schema object. Nil means no parameters.
	Parameters json.RawMessage
	// Mutates marks tools that change state (documentation and logs; the
	// allowlist is how a profile is kept read-only).
	Mutates bool
	// Guidance is how to use the tool, as "- " lines added to the
	// module's section of the system prompt of profiles that allow it.
	Guidance string
	Run      func(ctx context.Context, env Env, args json.RawMessage) (string, error)
}

// Module is the part of a tool name before the dot.
func (t Tool) Module() string { m, _, _ := strings.Cut(t.Name, "."); return m }

var nameRE = regexp.MustCompile(`^[a-z][a-z0-9_]*\.[a-z][a-z0-9_]*$`)

// wireName is the name sent to the model. OpenAI-style APIs only allow
// [a-zA-Z0-9_-] in function names.
func wireName(name string) string { return strings.Replace(name, ".", "__", 1) }

// Registry holds every tool from every enabled module.
type Registry struct {
	tools map[string]Tool
	order []string
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry { return &Registry{tools: map[string]Tool{}} }

// Add registers a tool; names must be unique and well-formed.
func (r *Registry) Add(t Tool) error {
	if !nameRE.MatchString(t.Name) {
		return fmt.Errorf("tool %q: name must be <module>.<tool> in lower snake case", t.Name)
	}
	if t.Run == nil {
		return fmt.Errorf("tool %s: no Run func", t.Name)
	}
	if _, dup := r.tools[t.Name]; dup {
		return fmt.Errorf("tool %s registered twice", t.Name)
	}
	if t.Parameters == nil {
		t.Parameters = json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`)
	}
	if !json.Valid(t.Parameters) {
		return fmt.Errorf("tool %s: parameters are not valid JSON", t.Name)
	}
	r.tools[t.Name] = t
	r.order = append(r.order, t.Name)
	return nil
}

// Names lists every registered tool in registration order.
func (r *Registry) Names() []string { return slices.Clone(r.order) }

// Select builds the toolset for an allowlist. Patterns are exact names,
// globs ("meals.*") or "*". A pattern that matches nothing is an error, so
// a typo in the config can't silently disable a tool.
func (r *Registry) Select(patterns []string) (Toolset, error) {
	ts := Toolset{byWire: map[string]Tool{}}
	for _, p := range patterns {
		if _, err := path.Match(p, ""); err != nil {
			return Toolset{}, fmt.Errorf("tool pattern %q: %w", p, err)
		}
		matched := false
		for _, name := range r.order {
			if ok, _ := path.Match(p, name); !ok {
				continue
			}
			matched = true
			if _, have := ts.byWire[wireName(name)]; !have {
				ts.byWire[wireName(name)] = r.tools[name]
				ts.list = append(ts.list, r.tools[name])
			}
		}
		if !matched {
			return Toolset{}, fmt.Errorf("tool pattern %q matches no tool (have: %s)", p, strings.Join(r.order, ", "))
		}
	}
	return ts, nil
}

// Toolset is an immutable, allowlisted set of tools.
type Toolset struct {
	byWire map[string]Tool
	list   []Tool
}

// Tools lists the tools in the set.
func (ts Toolset) Tools() []Tool { return slices.Clone(ts.list) }

// Names lists tool names.
func (ts Toolset) Names() []string {
	out := make([]string, len(ts.list))
	for i, t := range ts.list {
		out[i] = t.Name
	}
	return out
}

// Modules lists the modules that contribute at least one tool.
func (ts Toolset) Modules() []string {
	var out []string
	for _, t := range ts.list {
		if !slices.Contains(out, t.Module()) {
			out = append(out, t.Module())
		}
	}
	return out
}

// Has reports whether the set contains a tool by its real name.
func (ts Toolset) Has(name string) bool {
	_, ok := ts.byWire[wireName(name)]
	return ok
}

func (ts Toolset) lookup(wire string) (Tool, bool) {
	t, ok := ts.byWire[wire]
	return t, ok
}
