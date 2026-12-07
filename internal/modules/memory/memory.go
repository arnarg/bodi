// Package memory is bodi's long-term memory: facts and preferences kept
// across conversations, saved by the chat model and by a nightly job that
// reads the day's chats (docs/modules/memory.md). A person memory is
// private to its owner; a household memory is shared. A memory is never
// shown in a conversation whose members haven't already seen it.
package memory

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"path"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/arnarg/bodi/internal/agent"
	"github.com/arnarg/bodi/internal/config"
	"github.com/arnarg/bodi/internal/database"
	"github.com/arnarg/bodi/internal/domain"
	"github.com/arnarg/bodi/internal/llm"
	"github.com/arnarg/bodi/internal/module"
	"github.com/arnarg/bodi/internal/modules/memory/memorydb"
	"github.com/arnarg/bodi/internal/sched"
	"github.com/arnarg/bodi/internal/store"
)

//go:embed migrations/*.sql
var migrations embed.FS

// Config is the `modules.memory` section.
type Config struct {
	// MaxPerPerson caps person memories per person.
	MaxPerPerson int `yaml:"max_per_person"`
	// MaxHousehold caps household memories.
	MaxHousehold int `yaml:"max_household"`
	// ConsolidateModel is the model the nightly job uses; empty turns
	// the job off.
	ConsolidateModel string `yaml:"consolidate_model"`
	// ConsolidateAt is when the nightly job runs (HH:MM, household time).
	ConsolidateAt string `yaml:"consolidate_at"`
}

const (
	scopePerson    = "person"
	scopeHousehold = "household"

	sourceExplicit = "explicit"
	sourceInferred = "inferred"

	maxText = 2000
)

// Module is the memory module.
type Module struct {
	cfg      Config
	db       *sql.DB
	q        *memorydb.Queries
	st       *store.Store
	llm      llm.Model
	botName  string
	profiles map[string]bool // profiles allowing a memory tool
	loc      *time.Location
	log      *slog.Logger
	now      func() time.Time
}

// New is the module.Factory.
func New(ctx context.Context, deps module.Deps, node *yaml.Node) (module.Module, error) {
	cfg := Config{MaxPerPerson: 200, MaxHousehold: 200, ConsolidateAt: "03:30"}
	if err := module.Decode(node, &cfg); err != nil {
		return nil, fmt.Errorf("modules.memory: %w", err)
	}
	if cfg.MaxPerPerson < 1 || cfg.MaxHousehold < 1 {
		return nil, errors.New("modules.memory: max_per_person and max_household must be at least 1")
	}
	if _, err := time.Parse("15:04", cfg.ConsolidateAt); err != nil {
		return nil, fmt.Errorf("modules.memory: consolidate_at %q: want HH:MM", cfg.ConsolidateAt)
	}
	mig, err := fs.Sub(migrations, "migrations")
	if err != nil {
		return nil, err
	}
	if err := database.MigrateFS(ctx, deps.DB, mig, "goose_memory"); err != nil {
		return nil, err
	}
	m := &Module{cfg: cfg, db: deps.DB, q: memorydb.New(deps.DB), st: deps.Store, llm: deps.LLM,
		botName: "bodi", loc: deps.Location, log: deps.Log, now: time.Now}
	if m.loc == nil {
		m.loc = time.Local
	}
	if m.log == nil {
		m.log = slog.Default()
	}
	if deps.Config != nil {
		if deps.Config.BotName != "" {
			m.botName = deps.Config.BotName
		}
		m.profiles = memoryProfiles(deps.Config.Profiles, m.Tools())
	}
	return m, nil
}

// memoryProfiles names the profiles whose allowlist matches one of tools.
func memoryProfiles(profiles []config.Profile, tools []agent.Tool) map[string]bool {
	out := map[string]bool{}
	for _, p := range profiles {
		for _, pat := range p.Tools {
			for _, t := range tools {
				if ok, _ := path.Match(pat, t.Name); ok {
					out[p.Name] = true
				}
			}
		}
	}
	return out
}

func (m *Module) Name() string { return "memory" }

var errNoPerson = errors.New("memories are only kept for household members")

// visible reports whether mem may be shown to (and changed by, see
// canChange) the person being answered in this conversation.
func visible(mem memorydb.Memory, env agent.Env) bool {
	switch mem.Scope {
	case scopeHousehold:
		return true
	case scopePerson:
		return mem.PersonID != nil && *mem.PersonID == env.Person.ID && env.Person.ID != 0 &&
			(env.Conversation.Direct || mem.ConversationID == env.Conversation.ID)
	}
	return false
}

// canChange: person memories by their owner (where visible); household
// memories by adults or by whoever saved them.
func canChange(mem memorydb.Memory, env agent.Env) error {
	if mem.Scope == scopeHousehold && env.Person.Role != domain.RoleAdult &&
		(mem.SavedBy == nil || *mem.SavedBy != env.Person.ID) {
		return fmt.Errorf("only an adult or whoever saved it can change household memory %d", mem.ID)
	}
	return nil
}

// visibleMemories lists household memories, then the person's memories
// visible in this conversation.
func (m *Module) visibleMemories(ctx context.Context, env agent.Env) ([]memorydb.Memory, error) {
	rows, err := m.q.ListForPerson(ctx, &env.Person.ID)
	if err != nil {
		return nil, err
	}
	out := rows[:0]
	for _, r := range rows {
		if visible(r, env) {
			out = append(out, r)
		}
	}
	return out, nil
}

// lookup finds a memory visible here; anything else is "not found".
func (m *Module) lookup(ctx context.Context, env agent.Env, id int64) (memorydb.Memory, error) {
	mem, err := m.q.GetMemory(ctx, id)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !visible(mem, env)) {
		return memorydb.Memory{}, fmt.Errorf("there is no memory %d here", id)
	}
	return mem, err
}

func (m *Module) ts() string { return m.st.TS() }

// date renders a stored UTC timestamp as a local date.
func (m *Module) date(ts string) string {
	t, err := time.Parse(time.RFC3339, ts)
	if err != nil {
		return ts
	}
	return t.In(m.loc).Format("2006-01-02")
}

// line renders a memory for a prompt: "12 (2026-11-03, inferred): text".
func (m *Module) line(mem memorydb.Memory) string {
	meta := m.date(mem.UpdatedAt)
	if mem.Source == sourceInferred {
		meta += ", inferred"
	}
	return fmt.Sprintf("%d (%s): %s", mem.ID, meta, mem.Body)
}

// Prompt lists the memories visible here, so recalling them needs no
// tool call, and says how to keep them.
func (m *Module) Prompt(ctx context.Context, env agent.Env) (string, error) {
	if env.Person.ID == 0 {
		return "", nil
	}
	mems, err := m.visibleMemories(ctx, env)
	if err != nil {
		return "", err
	}
	name := env.Person.Name
	var household, own []memorydb.Memory
	for _, mem := range mems {
		if mem.Scope == scopeHousehold {
			household = append(household, mem)
		} else {
			own = append(own, mem)
		}
	}
	var sb strings.Builder
	if len(household) > 0 {
		sb.WriteString("- Household memories, shared with everyone (id (date): text):\n")
		for _, mem := range household {
			fmt.Fprintf(&sb, "  - %s\n", m.line(mem))
		}
	}
	if len(own) > 0 {
		fmt.Fprintf(&sb, "- %s's memories (id (date): text):\n", name)
		for _, mem := range own {
			fmt.Fprintf(&sb, "  - %s\n", m.line(mem))
		}
	} else {
		fmt.Fprintf(&sb, "- You have no memories of %s here yet.\n", name)
	}
	if !env.Conversation.Direct {
		fmt.Fprintf(&sb, "- What %s told you in private isn't shown in a group. If you need it, ask.\n", name)
	}
	sb.WriteString(`- "inferred" memories were picked up from earlier chats: check before relying on one for anything important.
`)
	return sb.String(), nil
}

func (m *Module) Tools() []agent.Tool {
	return []agent.Tool{
		{
			Name:        "memory.save",
			Description: "Save a lasting fact or preference. Scope \"person\" (default) keeps it private to the person you're talking to; \"household\" shares it with everyone.",
			Mutates:     true,
			Parameters: json.RawMessage(`{"type":"object","properties":{
				"text":{"type":"string","description":"one self-contained sentence naming who it's about, e.g. \"Arnar dislikes mushrooms\""},
				"scope":{"type":"string","enum":["person","household"]}},
				"required":["text"],"additionalProperties":false}`),
			Guidance: `- Save lasting facts and preferences people tell you with memory.save, even unasked: likes and dislikes, routines, people, dates, health and diet. Say in a word that you noted it. Don't save small talk, one-off requests, reminders, or what's already listed.
- Memories are private to the person unless meant for everyone; then save them with scope "household".`,
			Run: m.save,
		},
		{
			Name:        "memory.update",
			Description: "Replace the text of a memory that changed or was wrong.",
			Mutates:     true,
			Parameters: json.RawMessage(`{"type":"object","properties":{
				"id":{"type":"integer"},
				"text":{"type":"string","description":"the full new text"}},
				"required":["id","text"],"additionalProperties":false}`),
			Guidance: "- When a memory changes, memory.update it rather than saving another.",
			Run:      m.update,
		},
		{
			Name:        "memory.forget",
			Description: "Delete a memory.",
			Mutates:     true,
			Parameters: json.RawMessage(`{"type":"object","properties":{
				"id":{"type":"integer"}},"required":["id"],"additionalProperties":false}`),
			Guidance: "- memory.forget a memory when asked to, or when it's wrong.",
			Run:      m.forget,
		},
		{
			Name:        "memory.list",
			Description: "The memories visible in this conversation, with ids, scope and dates.",
			Run:         m.list,
		},
	}
}

func checkText(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" || len(s) > maxText {
		return "", fmt.Errorf("a memory must be 1..%d characters", maxText)
	}
	return s, nil
}

func (m *Module) save(ctx context.Context, env agent.Env, raw json.RawMessage) (string, error) {
	args, err := agent.Args[struct {
		Text  string `json:"text"`
		Scope string `json:"scope"`
	}](raw)
	if err != nil {
		return "", err
	}
	if env.Person.ID == 0 {
		return "", errNoPerson
	}
	text, err := checkText(args.Text)
	if err != nil {
		return "", err
	}
	p := memorydb.InsertMemoryParams{Body: text, Source: sourceExplicit, SavedBy: &env.Person.ID,
		ConversationID: env.Conversation.ID, Profile: env.Profile, CreatedAt: m.ts(), UpdatedAt: m.ts()}
	switch args.Scope {
	case "", scopePerson:
		n, err := m.q.CountPerson(ctx, &env.Person.ID)
		if err != nil {
			return "", err
		}
		if n >= int64(m.cfg.MaxPerPerson) {
			return "", fmt.Errorf("%s already has %d memories; forget or update some first", env.Person.Name, n)
		}
		p.Scope, p.PersonID = scopePerson, &env.Person.ID
	case scopeHousehold:
		n, err := m.q.CountHousehold(ctx)
		if err != nil {
			return "", err
		}
		if n >= int64(m.cfg.MaxHousehold) {
			return "", fmt.Errorf("the household already has %d memories; forget or update some first", n)
		}
		p.Scope = scopeHousehold
	default:
		return "", fmt.Errorf("scope must be person or household")
	}
	id, err := m.q.InsertMemory(ctx, p)
	if err != nil {
		return "", err
	}
	if p.Scope == scopeHousehold {
		return fmt.Sprintf("saved household memory %d", id), nil
	}
	return fmt.Sprintf("saved memory %d", id), nil
}

func (m *Module) update(ctx context.Context, env agent.Env, raw json.RawMessage) (string, error) {
	args, err := agent.Args[struct {
		ID   int64  `json:"id"`
		Text string `json:"text"`
	}](raw)
	if err != nil {
		return "", err
	}
	if env.Person.ID == 0 {
		return "", errNoPerson
	}
	text, err := checkText(args.Text)
	if err != nil {
		return "", err
	}
	mem, err := m.lookup(ctx, env, args.ID)
	if err != nil {
		return "", err
	}
	if err := canChange(mem, env); err != nil {
		return "", err
	}
	if _, err := m.q.UpdateMemory(ctx, memorydb.UpdateMemoryParams{Body: text, Source: sourceExplicit, UpdatedAt: m.ts(), ID: mem.ID}); err != nil {
		return "", err
	}
	return fmt.Sprintf("updated memory %d", mem.ID), nil
}

func (m *Module) forget(ctx context.Context, env agent.Env, raw json.RawMessage) (string, error) {
	args, err := agent.Args[struct {
		ID int64 `json:"id"`
	}](raw)
	if err != nil {
		return "", err
	}
	if env.Person.ID == 0 {
		return "", errNoPerson
	}
	mem, err := m.lookup(ctx, env, args.ID)
	if err != nil {
		return "", err
	}
	if err := canChange(mem, env); err != nil {
		return "", err
	}
	if _, err := m.q.DeleteMemory(ctx, mem.ID); err != nil {
		return "", err
	}
	return fmt.Sprintf("forgot memory %d", mem.ID), nil
}

func (m *Module) list(ctx context.Context, env agent.Env, _ json.RawMessage) (string, error) {
	if env.Person.ID == 0 {
		return "", errNoPerson
	}
	mems, err := m.visibleMemories(ctx, env)
	if err != nil {
		return "", err
	}
	type item struct {
		ID      int64  `json:"id"`
		Scope   string `json:"scope"`
		Text    string `json:"text"`
		Source  string `json:"source"`
		Saved   string `json:"saved"`
		Updated string `json:"updated"`
	}
	out := make([]item, len(mems))
	for i, mem := range mems {
		out[i] = item{mem.ID, mem.Scope, mem.Body, mem.Source, m.date(mem.CreatedAt), m.date(mem.UpdatedAt)}
	}
	return agent.JSON(out)
}

// Jobs schedules consolidation when a model is configured.
func (m *Module) Jobs() []sched.Job {
	if m.cfg.ConsolidateModel == "" || m.llm == nil {
		return nil
	}
	return []sched.Job{{Name: "memory.consolidate", Daily: m.cfg.ConsolidateAt, Run: m.Consolidate}}
}

// Check reports whether the nightly job runs, for `bodi check`.
func (m *Module) Check(context.Context) []module.Check {
	c := module.Check{Name: "memory consolidate"}
	switch {
	case m.cfg.ConsolidateModel == "":
		c.Skip, c.Info = true, "consolidate_model is not set"
	case m.llm == nil:
		c.Skip, c.Info = true, "no LLM key"
	default:
		c.OK, c.Info = true, fmt.Sprintf("%s, daily at %s", m.cfg.ConsolidateModel, m.cfg.ConsolidateAt)
	}
	return []module.Check{c}
}
