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
	"github.com/arnarg/bodi/internal/chat"
	"github.com/arnarg/bodi/internal/config"
	"github.com/arnarg/bodi/internal/domain"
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

// Triggerer decides whether a message nobody addressed to the bot should
// still start a run: a rule with a match (docs/modules/rules.md). Core
// asks only about messages from household members in conversations bound
// to a profile with reply policy "addressed" that allows one of the
// module's tools, newest message first, and stops at the first match. It
// runs on the conversation's worker before a run, so it must be quick: no
// I/O beyond a cache. Reporting a match counts as a firing.
type Triggerer interface {
	Trigger(ctx context.Context, author domain.Person, msg chat.Message) (Trigger, bool)
}

// Trigger says which rule woke the bot.
type Trigger struct {
	Ref  string // how the prompt and logs name the rule, e.g. "rule 3"
	Text string // the rule, shown to the model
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

// Notifier sends a notice to one conversation, unprompted, on behalf of
// a person (e.g. a reminder they set). Core only delivers when the
// conversation is bound to a profile that allows one of the module's tools
// and the person has written there before; otherwise it returns an error
// wrapping ErrNotAllowed. Modules should only pass conversation ids they
// got from agent.Env, never from model input.
type Notifier func(ctx context.Context, conversationID string, personID int64, n Notice) (Sent, error)

// Notice is what a Notifier sends. With only Text it goes out as is. With
// Phrase, core asks the model to word it in the voice of the
// conversation's profile (its prompt is the bot's personality) and sends
// Prefix + that + Suffix; Text is the fallback when there's no model or
// the call fails or is slow. Phrasing takes a model call, so a notice sent
// from a tool, inside a run, should leave Phrase empty.
type Notice struct {
	Text string
	// Phrase is what to say, for the model: every fact the message must
	// carry (names, times, the person's own wording), and nothing about
	// how to react to it, which belongs in Suffix.
	Phrase string
	// Prefix and Suffix wrap a phrased message verbatim: a marker emoji, a
	// note that must not be reworded. Text carries its own.
	Prefix, Suffix string
	// Earlier are the ids (Sent.NoticeID) of notices this one follows on
	// from, e.g. a reminder and its earlier nudges. The model sees what
	// they said, however much was said in the chat since, so it can build
	// on them instead of repeating itself. Only the module's own notices
	// to the same person in the same conversation are shown.
	Earlier []int64
}

// Sent identifies a message a Notifier sent. Reactions to it reach the
// module's ReactionHandler with the same NoticeID. NoticeID is 0 if the
// message was sent but couldn't be recorded (reactions to it are then
// only context for the model).
type Sent struct {
	NoticeID int64
}

// ReactionHandler receives reactions to the module's own notices. Core
// only passes on a reaction from the person the notice was for, in a
// conversation still bound to a profile that uses the module; reactions
// to anything else never reach a module. Every reaction is also logged as
// context for the model, and none of them starts an agent run.
//
// OnReaction runs on the receive path: it should be quick (a database
// write, at most one message).
type ReactionHandler interface {
	OnReaction(ctx context.Context, r Reaction) error
}

// Reaction is a reaction to one of the module's notices.
type Reaction struct {
	NoticeID int64
	Person   domain.Person // who reacted: the person the notice was for
	Emoji    string
	Removed  bool // the person took the reaction back
}

// ReadHandler receives read receipts for the module's own notices, under
// the same rules as ReactionHandler: only from the person the notice was
// for, in a conversation still bound to a profile that uses the module.
// Transports without receipts never call it, and people can turn them
// off, so a module may use reads only to hold back, never to require.
type ReadHandler interface {
	OnRead(ctx context.Context, r Read) error
}

// Read is a read receipt for one of the module's notices.
type Read struct {
	NoticeID int64
	Person   domain.Person
	At       time.Time // when core got the receipt
}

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
