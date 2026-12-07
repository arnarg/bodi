package memory

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/arnarg/bodi/internal/chat"
	"github.com/arnarg/bodi/internal/llm"
	"github.com/arnarg/bodi/internal/modules/memory/memorydb"
	"github.com/arnarg/bodi/internal/store"
)

const (
	// batchSize is how many logged messages go into one model call.
	batchSize = 200
	// maxBatches caps the calls per conversation per run; the rest of a
	// long backlog waits for the next night.
	maxBatches = 10
	// maxOps caps the operations applied per call.
	maxOps = 50
)

// Consolidate reads each memory-using conversation's new messages and
// applies the memory changes a model proposes (docs/modules/memory.md).
// A failing conversation doesn't stop the others; its batch is read
// again next time.
func (m *Module) Consolidate(ctx context.Context) error {
	if m.llm == nil {
		return errors.New("memory: no language model configured")
	}
	if m.cfg.ConsolidateModel == "" {
		return errors.New("memory: consolidate_model is not set")
	}
	convs, err := m.st.Conversations(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, c := range convs {
		if !m.profiles[c.Profile] {
			continue
		}
		if err := m.consolidateConversation(ctx, c); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			errs = append(errs, fmt.Errorf("%s: %w", c.ConversationID, err))
		}
	}
	return errors.Join(errs...)
}

func (m *Module) consolidateConversation(ctx context.Context, c store.LoggedConversation) error {
	cursor, err := m.q.GetCursor(ctx, memorydb.GetCursorParams{Transport: c.Transport, ConversationID: c.ConversationID})
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	for range maxBatches {
		if cursor >= c.MaxID {
			return nil
		}
		msgs, err := m.st.MessagesAfter(ctx, c.Transport, c.ConversationID, cursor, batchSize)
		if err != nil {
			return err
		}
		if len(msgs) == 0 {
			return nil
		}
		if err := m.consolidateBatch(ctx, c, msgs); err != nil {
			return err
		}
		cursor = msgs[len(msgs)-1].ID
	}
	return nil
}

// target is what one batch may write: the scope of new memories, the
// memories it may change, and others it should know about.
type target struct {
	direct     bool
	owner      int64 // person whose direct chat this is
	ownerName  string
	changeable []memorydb.Memory
	reference  []memorydb.Memory
}

func (m *Module) target(ctx context.Context, convID string, msgs []store.LoggedMessage) (target, bool, error) {
	t := target{direct: strings.HasPrefix(convID, chat.DirectPrefix)}
	if !t.direct {
		hh, err := m.q.ListHousehold(ctx)
		if err != nil {
			return t, false, err
		}
		ref, err := m.q.ListPersonInConversation(ctx, convID)
		t.changeable, t.reference = hh, ref
		return t, true, err
	}
	for _, msg := range msgs {
		if !msg.Outgoing && msg.PersonID != 0 {
			t.owner = msg.PersonID
			break
		}
	}
	if t.owner == 0 {
		return t, false, nil
	}
	p, ok, err := m.st.PersonByID(ctx, t.owner)
	if err != nil || !ok {
		return t, false, err
	}
	t.ownerName = p.Name
	own, err := m.q.ListPerson(ctx, &t.owner)
	if err != nil {
		return t, false, err
	}
	hh, err := m.q.ListHousehold(ctx)
	t.changeable, t.reference = own, hh
	return t, true, err
}

type operation struct {
	Op   string `json:"op"`
	ID   int64  `json:"id"`
	Text string `json:"text"`
}

type answer struct {
	Operations []operation `json:"operations"`
}

var answerSchema = json.RawMessage(`{"type":"object","additionalProperties":false,"required":["operations"],
"properties":{"operations":{"type":"array","items":{"type":"object","additionalProperties":false,
"required":["op","id","text"],"properties":{
"op":{"type":"string","enum":["add","update","delete"]},
"id":{"type":"integer"},
"text":{"type":"string"}}}}}}`)

const systemPrompt = `You keep the long-term memory of %s, a chat assistant for one household. You get new messages from one conversation and the memories that already exist. Decide what to change.

Remember lasting facts that will help later: preferences, likes and dislikes, routines, plans and dates, people and places, contacts, health and diet, and decisions the household made. Write each memory as one short, self-contained sentence that names who it is about ("Arnar dislikes mushrooms", not "dislikes mushrooms"). Use absolute dates ("on 2027-01-05"), never "tomorrow".

Don't remember small talk, one-off requests the assistant already handled, things only the assistant said, reminders (they are kept elsewhere), guesses, or anything someone asked to forget or not to remember. Never store passwords, PINs, card or ID numbers.

Operations:
- add (id 0): a new memory that isn't covered yet.
- update (id, full new text): a memory you may change that the messages correct or add to. Prefer one update over an add plus a delete.
- delete (id, text ""): a memory you may change, marked inferred, that the messages show is no longer true or that repeats another.

Most conversations need no changes; then answer with an empty list.`

func (m *Module) consolidateBatch(ctx context.Context, c store.LoggedConversation, msgs []store.LoggedMessage) error {
	last := msgs[len(msgs)-1].ID
	lines := m.transcript(msgs)
	t, ok, err := m.target(ctx, c.ConversationID, msgs)
	if err != nil {
		return err
	}
	if !ok || len(lines) == 0 { // nothing from a household member: just move on
		return m.setCursor(ctx, m.q, c, last)
	}
	user, err := m.userPrompt(ctx, t, lines)
	if err != nil {
		return err
	}
	msgsIn := []llm.Message{{Role: llm.RoleSystem, Content: fmt.Sprintf(systemPrompt, m.botName)}, {Role: llm.RoleUser, Content: user}}
	start := time.Now()
	raw, usage, err := m.llm.CompleteJSON(ctx, m.cfg.ConsolidateModel, msgsIn, "memory_operations", answerSchema)
	var ans answer
	if err == nil {
		if derr := json.Unmarshal([]byte(raw), &ans); derr != nil {
			err = fmt.Errorf("decode answer: %w", derr)
		}
	}
	if _, rerr := m.st.RecordAgentRun(ctx, store.AgentRun{
		Kind: "memory.consolidate", Profile: c.Profile, ConversationID: c.ConversationID, Trigger: "job",
		Model: m.cfg.ConsolidateModel, InputSummary: fmt.Sprintf("%d messages up to %d", len(msgs), last),
		Transcript: map[string]any{"messages": msgsIn, "response": raw},
		TokensIn:   usage.TokensIn, TokensOut: usage.TokensOut, Duration: time.Since(start), Err: err,
	}); rerr != nil {
		m.log.Warn("memory: record run", "err", rerr)
	}
	if err != nil {
		return err
	}
	return m.apply(ctx, c, t, ans.Operations, last)
}

// transcript renders the batch for the model. It returns nothing when no
// household member wrote anything in it.
func (m *Module) transcript(msgs []store.LoggedMessage) []string {
	var lines []string
	fromPerson := false
	for _, msg := range msgs {
		if msg.Kind == "reaction" {
			continue
		}
		var parts []string
		for _, a := range msg.Attachments {
			switch {
			case a.Transcript != "":
				parts = append(parts, fmt.Sprintf("[voice message: %s]", a.Transcript))
			case a.IsImage():
				parts = append(parts, "[photo]")
			default:
				parts = append(parts, "[file]")
			}
		}
		if b := strings.TrimSpace(msg.Body); b != "" {
			parts = append(parts, b)
		}
		if len(parts) == 0 {
			continue
		}
		name := msg.AuthorName
		if msg.Outgoing {
			name = m.botName
		} else if msg.PersonID != 0 {
			fromPerson = true
		}
		when := time.UnixMilli(msg.SentTS).In(m.loc).Format("2006-01-02 15:04")
		lines = append(lines, fmt.Sprintf("[%s] %s: %s", when, name, strings.Join(parts, " ")))
	}
	if !fromPerson {
		return nil
	}
	return lines
}

func (m *Module) userPrompt(ctx context.Context, t target, lines []string) (string, error) {
	now := m.now()
	var sb strings.Builder
	fmt.Fprintf(&sb, "Today is %s.\n", now.In(m.loc).Format("Monday 2006-01-02"))
	if persons, err := m.st.Persons(ctx); err != nil {
		return "", err
	} else if len(persons) > 0 {
		sb.WriteString("Household members:")
		for i, p := range persons {
			sep := ","
			if i == 0 {
				sep = ""
			}
			fmt.Fprintf(&sb, "%s %s (%s", sep, p.Name, p.Role)
			if age, ok := p.AgeYears(now); ok {
				fmt.Fprintf(&sb, ", %d", int(age))
			}
			sb.WriteString(")")
		}
		sb.WriteString("\n")
	}
	if t.direct {
		fmt.Fprintf(&sb, "\nThis is a private chat with %s. Memories you add are %s's own; never add facts about others as anyone else's.\n", t.ownerName, t.ownerName)
	} else {
		sb.WriteString("\nThis is a group chat. Memories you add are shared with the whole household.\n")
	}
	sb.WriteString("\nMemories you may change (id (date): text):\n")
	if len(t.changeable) == 0 {
		sb.WriteString("(none)\n")
	}
	for _, mem := range t.changeable {
		fmt.Fprintf(&sb, "- %s\n", m.line(mem))
	}
	if len(t.reference) > 0 {
		sb.WriteString("\nOther memories, for reference only (don't add them again):\n")
		for _, mem := range t.reference {
			fmt.Fprintf(&sb, "- %s\n", mem.Body)
		}
	}
	sb.WriteString("\nNew messages:\n")
	sb.WriteString(strings.Join(lines, "\n"))
	sb.WriteString("\n")
	return sb.String(), nil
}

// apply checks and writes the operations and the cursor in one
// transaction. Invalid operations are dropped and logged.
func (m *Module) apply(ctx context.Context, c store.LoggedConversation, t target, ops []operation, last int64) error {
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	q := m.q.WithTx(tx)

	changeable := map[int64]memorydb.Memory{}
	seen := map[string]bool{}
	for _, mem := range append(append([]memorydb.Memory(nil), t.changeable...), t.reference...) {
		seen[norm(mem.Body)] = true
	}
	for _, mem := range t.changeable {
		changeable[mem.ID] = mem
	}
	var added, updated, deleted, dropped int
	drop := func(op operation, why string) {
		dropped++
		m.log.Info("memory: dropped operation", "conversation", c.ConversationID, "op", op.Op, "id", op.ID, "why", why)
	}
	if len(ops) > maxOps {
		m.log.Warn("memory: too many operations", "conversation", c.ConversationID, "got", len(ops), "applying", maxOps)
		ops = ops[:maxOps]
	}
	for _, op := range ops {
		switch op.Op {
		case "add":
			text, err := checkText(op.Text)
			if err != nil {
				drop(op, "bad text")
				continue
			}
			if seen[norm(text)] {
				drop(op, "duplicate")
				continue
			}
			p := memorydb.InsertMemoryParams{Body: text, Source: sourceInferred, ConversationID: c.ConversationID,
				Profile: c.Profile, CreatedAt: m.ts(), UpdatedAt: m.ts()}
			var n int64
			if t.direct {
				p.Scope, p.PersonID = scopePerson, &t.owner
				n, err = q.CountPerson(ctx, &t.owner)
				if err == nil && n >= int64(m.cfg.MaxPerPerson) {
					drop(op, "max_per_person reached")
					continue
				}
			} else {
				p.Scope = scopeHousehold
				n, err = q.CountHousehold(ctx)
				if err == nil && n >= int64(m.cfg.MaxHousehold) {
					drop(op, "max_household reached")
					continue
				}
			}
			if err != nil {
				return err
			}
			if _, err := q.InsertMemory(ctx, p); err != nil {
				return err
			}
			seen[norm(text)] = true
			added++
		case "update":
			mem, ok := changeable[op.ID]
			if !ok {
				drop(op, "not changeable")
				continue
			}
			text, err := checkText(op.Text)
			if err != nil {
				drop(op, "bad text")
				continue
			}
			if text == mem.Body {
				continue
			}
			if _, err := q.UpdateMemory(ctx, memorydb.UpdateMemoryParams{Body: text, Source: sourceInferred, UpdatedAt: m.ts(), ID: mem.ID}); err != nil {
				return err
			}
			mem.Body, mem.Source = text, sourceInferred
			changeable[mem.ID] = mem
			seen[norm(text)] = true
			updated++
		case "delete":
			mem, ok := changeable[op.ID]
			if !ok {
				drop(op, "not changeable")
				continue
			}
			if mem.Source != sourceInferred {
				drop(op, "explicit memories are never deleted by the job")
				continue
			}
			if _, err := q.DeleteMemory(ctx, mem.ID); err != nil {
				return err
			}
			delete(changeable, mem.ID)
			deleted++
		default:
			drop(op, "unknown op")
		}
	}
	if err := m.setCursor(ctx, q, c, last); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	m.log.Info("memory: consolidated", "conversation", c.ConversationID, "up_to", last,
		"added", added, "updated", updated, "deleted", deleted, "dropped", dropped)
	return nil
}

func (m *Module) setCursor(ctx context.Context, q *memorydb.Queries, c store.LoggedConversation, last int64) error {
	return q.SetCursor(ctx, memorydb.SetCursorParams{Transport: c.Transport, ConversationID: c.ConversationID, LastMessageID: last, UpdatedAt: m.ts()})
}

// norm is the text compared for duplicates.
func norm(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}
