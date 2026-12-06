// Package module is the contract between core and feature modules
// (docs/design.md §6). A module contributes tools, scheduled jobs and
// optionally prompt context and health checks; it owns its own tables and
// its own config section. Modules don't import each other: shared state
// goes through core (persons, settings, the message log) and capabilities
// are exposed as tools.
package module

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/arnarg/bodi/internal/agent"
	"github.com/arnarg/bodi/internal/config"
	"github.com/arnarg/bodi/internal/llm"
	"github.com/arnarg/bodi/internal/sched"
	"github.com/arnarg/bodi/internal/store"
)

// Module is a feature.
type Module interface {
	Name() string
	// Tools are registered as "<name>.<tool>"; profiles opt in to them.
	Tools() []agent.Tool
	// Jobs are scheduled as "<name>.<job>".
	Jobs() []sched.Job
}

// Prompter adds per-run context to the system prompt of profiles that
// use at least one of the module's tools.
type Prompter interface {
	Prompt(ctx context.Context, env agent.Env) (string, error)
}

// Checker probes the module's external dependencies for `bodi check`.
type Checker interface {
	Check(ctx context.Context) []Check
}

// Check is one line of `bodi check`.
type Check struct {
	Name string
	OK   bool
	Skip bool
	Info string
}

// Poster sends a message to the module's conversations: the groups bound
// to profiles that allow at least one of the module's tools. Modules
// can't address arbitrary chats.
type Poster func(ctx context.Context, text string) error

// Notifier sends text to one conversation, unprompted, on behalf of a
// person (e.g. a reminder they set). Core only delivers when the
// conversation is bound to a profile that allows one of the module's tools
// and the person has written there before; otherwise it returns an error
// wrapping ErrNotAllowed. Modules should only pass conversation ids they
// got from agent.Env, never from model input.
type Notifier func(ctx context.Context, conversationID string, personID int64, text string) error

// ErrNotAllowed is returned by a Notifier for a conversation the module
// may not post to. Retrying won't help.
var ErrNotAllowed = errors.New("not allowed to post there")

// Deps is what core hands a module.
type Deps struct {
	Config   *config.Config
	DB       *sql.DB
	Store    *store.Store
	LLM      llm.Model // nil when no LLM key is configured
	Location *time.Location
	Log      *slog.Logger
	Post     Poster   // valid once the bot is running
	Notify   Notifier // valid once the bot is running
}

// Factory builds a module from its config section (nil when the section
// is empty). It runs the module's migrations.
type Factory func(ctx context.Context, deps Deps, cfg *yaml.Node) (Module, error)

// Decode decodes a module's config section into v, which should already
// hold defaults. Unknown keys are errors.
func Decode(node *yaml.Node, v any) error {
	if node == nil || node.Kind == 0 || node.Tag == "!!null" {
		return nil
	}
	b, err := yaml.Marshal(node)
	if err != nil {
		return err
	}
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	return dec.Decode(v)
}
