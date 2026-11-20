// Package notes is per-person memory: things a household member asks the
// bot to remember. Notes belong to the person, not the profile, and every
// tool is scoped to the person the bot is answering (docs/modules/notes.md).
package notes

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/arnarg/bodi/internal/agent"
	"github.com/arnarg/bodi/internal/database"
	"github.com/arnarg/bodi/internal/module"
	"github.com/arnarg/bodi/internal/modules/notes/notesdb"
	"github.com/arnarg/bodi/internal/sched"
	"github.com/arnarg/bodi/internal/store"
)

//go:embed migrations/*.sql
var migrations embed.FS

// Config is the `modules.notes` section.
type Config struct {
	// MaxPerPerson caps stored notes per person.
	MaxPerPerson int `yaml:"max_per_person"`
}

// Module is the notes module.
type Module struct {
	cfg Config
	q   *notesdb.Queries
	st  *store.Store
}

// New is the module.Factory.
func New(ctx context.Context, deps module.Deps, node *yaml.Node) (module.Module, error) {
	cfg := Config{MaxPerPerson: 200}
	if err := module.Decode(node, &cfg); err != nil {
		return nil, fmt.Errorf("modules.notes: %w", err)
	}
	mig, err := fs.Sub(migrations, "migrations")
	if err != nil {
		return nil, err
	}
	if err := database.MigrateFS(ctx, deps.DB, mig, "goose_notes"); err != nil {
		return nil, err
	}
	return &Module{cfg: cfg, q: notesdb.New(deps.DB), st: deps.Store}, nil
}

func (m *Module) Name() string      { return "notes" }
func (m *Module) Jobs() []sched.Job { return nil }

var errNoPerson = errors.New("notes are only kept for household members")

// Prompt lists the person's notes so the model doesn't need a tool call
// to recall them.
func (m *Module) Prompt(ctx context.Context, env agent.Env) (string, error) {
	if env.Person.ID == 0 {
		return "", nil
	}
	rows, err := m.q.ListNotes(ctx, env.Person.ID)
	if err != nil {
		return "", err
	}
	if len(rows) == 0 {
		return fmt.Sprintf("- %s has no saved notes. Save one with notes.remember when they ask you to remember something.", env.Person.Name), nil
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "- Notes %s asked you to remember (id: text):\n", env.Person.Name)
	for _, r := range rows {
		fmt.Fprintf(&sb, "  - %d: %s\n", r.ID, r.Body)
	}
	return sb.String(), nil
}

func (m *Module) Tools() []agent.Tool {
	return []agent.Tool{
		{
			Name:        "notes.remember",
			Description: "Save a note for the person you're talking to. Only when they ask you to remember something.",
			Mutates:     true,
			Parameters: json.RawMessage(`{"type":"object","properties":{
				"text":{"type":"string","description":"the note, self-contained"}},
				"required":["text"],"additionalProperties":false}`),
			Run: func(ctx context.Context, env agent.Env, raw json.RawMessage) (string, error) {
				args, err := agent.Args[struct {
					Text string `json:"text"`
				}](raw)
				if err != nil {
					return "", err
				}
				if env.Person.ID == 0 {
					return "", errNoPerson
				}
				text := strings.TrimSpace(args.Text)
				if text == "" || len(text) > 2000 {
					return "", errors.New("a note must be 1..2000 characters")
				}
				if rows, err := m.q.ListNotes(ctx, env.Person.ID); err != nil {
					return "", err
				} else if len(rows) >= m.cfg.MaxPerPerson {
					return "", fmt.Errorf("%s already has %d notes; forget some first", env.Person.Name, len(rows))
				}
				id, err := m.q.InsertNote(ctx, notesdb.InsertNoteParams{PersonID: env.Person.ID, Body: text, Profile: env.Profile, CreatedAt: m.st.TS()})
				if err != nil {
					return "", err
				}
				return fmt.Sprintf("saved note %d", id), nil
			},
		},
		{
			Name:        "notes.list",
			Description: "The notes saved for the person you're talking to.",
			Run: func(ctx context.Context, env agent.Env, _ json.RawMessage) (string, error) {
				if env.Person.ID == 0 {
					return "", errNoPerson
				}
				rows, err := m.q.ListNotes(ctx, env.Person.ID)
				if err != nil {
					return "", err
				}
				type note struct {
					ID      int64  `json:"id"`
					Text    string `json:"text"`
					SavedAt string `json:"saved_at"`
				}
				out := make([]note, len(rows))
				for i, r := range rows {
					out[i] = note{r.ID, r.Body, r.CreatedAt}
				}
				return agent.JSON(out)
			},
		},
		{
			Name:        "notes.forget",
			Description: "Delete one of the notes of the person you're talking to.",
			Mutates:     true,
			Parameters: json.RawMessage(`{"type":"object","properties":{
				"id":{"type":"integer"}},"required":["id"],"additionalProperties":false}`),
			Run: func(ctx context.Context, env agent.Env, raw json.RawMessage) (string, error) {
				args, err := agent.Args[struct {
					ID int64 `json:"id"`
				}](raw)
				if err != nil {
					return "", err
				}
				if env.Person.ID == 0 {
					return "", errNoPerson
				}
				n, err := m.q.DeleteNote(ctx, notesdb.DeleteNoteParams{PersonID: env.Person.ID, ID: args.ID})
				if err != nil {
					return "", err
				}
				if n == 0 {
					return "", fmt.Errorf("%s has no note %d", env.Person.Name, args.ID)
				}
				return fmt.Sprintf("forgot note %d", args.ID), nil
			},
		},
	}
}
