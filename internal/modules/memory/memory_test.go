package memory

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/arnarg/bodi/internal/agent"
	"github.com/arnarg/bodi/internal/chat"
	"github.com/arnarg/bodi/internal/config"
	"github.com/arnarg/bodi/internal/database"
	"github.com/arnarg/bodi/internal/domain"
	"github.com/arnarg/bodi/internal/llm"
	"github.com/arnarg/bodi/internal/llm/fake"
	"github.com/arnarg/bodi/internal/module"
	"github.com/arnarg/bodi/internal/store"
	"gopkg.in/yaml.v3"
)

var reykjavik, _ = time.LoadLocation("Atlantic/Reykjavik")

type harness struct {
	db     *sql.DB
	st     *store.Store
	m      *Module
	model  *fake.Model
	arnar  domain.Person
	leo    domain.Person
	group  chat.Conversation
	now    time.Time
	sentTS int64
}

var testProfiles = []config.Profile{
	{Name: "assistant", Tools: []string{"memory.*", "people.list"}},
	{Name: "family", Tools: []string{"memory.save", "meals.*"}},
	{Name: "meals", Tools: []string{"meals.*"}},
}

func openDB(t *testing.T) (*sql.DB, *store.Store) {
	t.Helper()
	ctx := context.Background()
	db, err := database.Open(filepath.Join(t.TempDir(), "m.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := database.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	st := store.New(db)
	if err := st.SeedHousehold(ctx, config.Household{Members: []config.Member{
		{Name: "Arnar", Role: "adult", ChatID: "u-arnar"},
		{Name: "Leo", Role: "child", ChatID: "u-leo"},
	}}); err != nil {
		t.Fatal(err)
	}
	return db, st
}

func newHarness(t *testing.T, section string) *harness {
	t.Helper()
	db, st := openDB(t)
	return start(t, db, st, section)
}

func start(t *testing.T, db *sql.DB, st *store.Store, section string) *harness {
	t.Helper()
	ctx := context.Background()
	h := &harness{db: db, st: st, model: &fake.Model{}, group: chat.GroupConversation("family"),
		now: time.Date(2026, 12, 7, 3, 30, 0, 0, time.UTC), sentTS: time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC).UnixMilli()}
	st.SetClock(func() time.Time { return h.now })
	var node yaml.Node
	if section != "" {
		if err := yaml.Unmarshal([]byte(section), &node); err != nil {
			t.Fatal(err)
		}
		node = *node.Content[0]
	}
	mod, err := New(ctx, module.Deps{DB: db, Store: st, LLM: h.model, Location: reykjavik, Log: slog.New(slog.DiscardHandler),
		Config: &config.Config{BotName: "bodi", Profiles: testProfiles}}, &node)
	if err != nil {
		t.Fatal(err)
	}
	h.m = mod.(*Module)
	h.m.now = func() time.Time { return h.now }
	h.arnar, _, _ = st.PersonByName(ctx, "Arnar")
	h.leo, _, _ = st.PersonByName(ctx, "Leo")
	return h
}

func (h *harness) dm(p domain.Person) agent.Env {
	return agent.Env{Profile: "assistant", Conversation: chat.DirectConversation("u-" + strings.ToLower(p.Name)), Person: p, Now: h.now, Location: reykjavik}
}

func (h *harness) inGroup(p domain.Person) agent.Env {
	return agent.Env{Profile: "family", Conversation: h.group, Person: p, Now: h.now, Location: reykjavik}
}

func (h *harness) call(t *testing.T, env agent.Env, tool, args string) (string, error) {
	t.Helper()
	for _, tl := range h.m.Tools() {
		if tl.Name == "memory."+tool {
			return tl.Run(context.Background(), env, json.RawMessage(args))
		}
	}
	t.Fatalf("no tool %s", tool)
	return "", nil
}

func (h *harness) must(t *testing.T, env agent.Env, tool, args string) string {
	t.Helper()
	out, err := h.call(t, env, tool, args)
	if err != nil {
		t.Fatalf("%s %s: %v", tool, args, err)
	}
	return out
}

func (h *harness) prompt(t *testing.T, env agent.Env) string {
	t.Helper()
	p, err := h.m.Prompt(context.Background(), env)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// log records a message in the log; p nil means the bot wrote it.
func (h *harness) log(t *testing.T, conv chat.Conversation, profile string, p *domain.Person, body string) {
	t.Helper()
	h.sentTS += 60_000
	r := store.MessageRecord{Transport: "console", ConversationID: conv.ID, SentTS: h.sentTS, Kind: "text", Body: body, Profile: profile}
	if p == nil {
		r.Outgoing, r.AuthorID, r.AuthorName = true, "bot", "bodi"
	} else {
		r.AuthorID, r.AuthorName, r.PersonID = "u-"+strings.ToLower(p.Name), p.Name, &p.ID
	}
	if _, _, err := h.st.RecordMessage(context.Background(), r); err != nil {
		t.Fatal(err)
	}
}

func (h *harness) count(t *testing.T, where string, args ...any) int {
	t.Helper()
	var n int
	if err := h.db.QueryRow("SELECT COUNT(*) FROM memories WHERE "+where, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestNotesAreMovedOver(t *testing.T) {
	ctx := context.Background()
	db, st := openDB(t)
	arnar, _, _ := st.PersonByName(ctx, "Arnar")
	// The notes module's schema and two notes, as an older bodi left them.
	for _, q := range []string{
		`CREATE TABLE goose_notes (id INTEGER PRIMARY KEY, version_id INTEGER NOT NULL, is_applied INTEGER NOT NULL, tstamp TIMESTAMP DEFAULT (datetime('now')))`,
		`CREATE TABLE notes (id INTEGER PRIMARY KEY, person_id INTEGER NOT NULL REFERENCES persons(id) ON DELETE CASCADE,
			body TEXT NOT NULL, profile TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL)`,
		fmt.Sprintf(`INSERT INTO notes VALUES (4, %d, 'likes tea', 'assistant', '2026-11-21T10:00:00Z')`, arnar.ID),
		fmt.Sprintf(`INSERT INTO notes VALUES (9, %d, 'dentist is Dr. Sigga', 'assistant', '2026-11-22T10:00:00Z')`, arnar.ID),
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	h := start(t, db, st, "")
	if n := h.count(t, "scope = 'person' AND source = 'explicit' AND person_id = ? AND saved_by = ? AND id IN (4, 9) AND created_at = updated_at", arnar.ID, arnar.ID); n != 2 {
		t.Fatalf("moved %d notes, want 2", n)
	}
	var tables int
	_ = db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name IN ('notes', 'goose_notes')`).Scan(&tables)
	if tables != 0 {
		t.Errorf("notes tables left: %d", tables)
	}
	// Imported notes are shown in direct chats, not in groups.
	if p := h.prompt(t, h.dm(arnar)); !strings.Contains(p, "4 (2026-11-21): likes tea") || !strings.Contains(p, "9 (2026-11-22): dentist is Dr. Sigga") {
		t.Errorf("dm prompt:\n%s", p)
	}
	if p := h.prompt(t, h.inGroup(arnar)); strings.Contains(p, "likes tea") {
		t.Errorf("group prompt shows a private note:\n%s", p)
	}
	// New memories continue after the imported ids.
	if out := h.must(t, h.dm(arnar), "save", `{"text":"Arnar runs on Sundays"}`); out != "saved memory 10" {
		t.Errorf("save = %q", out)
	}
}

func TestVisibility(t *testing.T) {
	h := newHarness(t, "")
	dm := h.dm(h.arnar)
	group := h.inGroup(h.arnar)
	other := group
	other.Conversation = chat.GroupConversation("other")

	h.must(t, dm, "save", `{"text":"Arnar is planning a surprise trip for Ally"}`)       // 1: private
	h.must(t, group, "save", `{"text":"Arnar is off sugar in December"}`)                // 2: said in the group
	h.must(t, dm, "save", `{"text":"The plumber is Jón, 555 1234","scope":"household"}`) // 3: shared
	h.must(t, h.dm(h.leo), "save", `{"text":"Leo's favourite colour is green"}`)         // 4: Leo's

	cases := []struct {
		env        agent.Env
		want, hide []string
	}{
		{dm, []string{"surprise trip", "off sugar", "plumber"}, []string{"green"}},
		{group, []string{"off sugar", "plumber"}, []string{"surprise trip", "green"}},
		{other, []string{"plumber"}, []string{"surprise trip", "off sugar", "green"}},
		{h.dm(h.leo), []string{"green", "plumber"}, []string{"surprise trip", "off sugar"}},
	}
	for i, c := range cases {
		p := h.prompt(t, c.env)
		list := h.must(t, c.env, "list", `{}`)
		for _, w := range c.want {
			if !strings.Contains(p, w) || !strings.Contains(list, w) {
				t.Errorf("case %d: missing %q:\n%s\n%s", i, w, p, list)
			}
		}
		for _, w := range c.hide {
			if strings.Contains(p, w) || strings.Contains(list, w) {
				t.Errorf("case %d: shows %q:\n%s\n%s", i, w, p, list)
			}
		}
	}

	if p := h.prompt(t, group); !strings.Contains(p, "told you in private isn't shown") {
		t.Errorf("group prompt doesn't say private memories are hidden:\n%s", p)
	}

	// What isn't visible can't be touched, and looks like it doesn't exist.
	for _, try := range []struct {
		env agent.Env
		id  int
	}{{group, 1}, {other, 2}, {h.dm(h.leo), 1}, {dm, 4}, {dm, 99}} {
		_, err := h.call(t, try.env, "forget", fmt.Sprintf(`{"id":%d}`, try.id))
		if err == nil || err.Error() != fmt.Sprintf("there is no memory %d here", try.id) {
			t.Errorf("forget %d from %s: %v", try.id, try.env.Conversation.ID, err)
		}
	}
	if h.count(t, "1") != 4 {
		t.Fatal("a memory was deleted")
	}

	// Strangers get nothing.
	stranger := agent.Env{Conversation: chat.DirectConversation("x"), Person: domain.Person{Name: "X"}}
	if _, err := h.call(t, stranger, "save", `{"text":"hi"}`); err == nil {
		t.Error("stranger saved a memory")
	}
	if p := h.prompt(t, stranger); p != "" {
		t.Errorf("stranger prompt: %q", p)
	}
}

func TestUpdateForgetAndPermissions(t *testing.T) {
	h := newHarness(t, "max_per_person: 2\nmax_household: 2\n")
	dm := h.dm(h.arnar)
	leo := h.dm(h.leo)
	h.must(t, dm, "save", `{"text":"The plumber is Jón","scope":"household"}`)    // 1
	h.must(t, leo, "save", `{"text":"Leo's tooth fell out","scope":"household"}`) // 2
	if _, err := h.call(t, dm, "save", `{"text":"one too many","scope":"household"}`); err == nil || !strings.Contains(err.Error(), "already has 2") {
		t.Errorf("household cap: %v", err)
	}
	if _, err := h.call(t, leo, "forget", `{"id":1}`); err == nil || !strings.Contains(err.Error(), "only an adult") {
		t.Errorf("child forgetting an adult's household memory: %v", err)
	}
	if _, err := h.call(t, leo, "update", `{"id":1,"text":"The plumber is a dinosaur"}`); err == nil {
		t.Error("child updated an adult's household memory")
	}
	h.must(t, leo, "update", `{"id":2,"text":"Leo lost his first tooth on 2026-12-06"}`)
	h.must(t, dm, "update", `{"id":2,"text":"Leo lost his first tooth on 6 December 2026"}`) // adults can change any
	h.must(t, dm, "forget", `{"id":1}`)
	if _, err := h.call(t, dm, "update", `{"id":2,"text":"  "}`); err == nil {
		t.Error("empty text accepted")
	}
	if _, err := h.call(t, dm, "save", `{"text":"x","scope":"everyone"}`); err == nil {
		t.Error("bad scope accepted")
	}

	h.must(t, dm, "save", `{"text":"a"}`)
	h.must(t, dm, "save", `{"text":"b"}`)
	if _, err := h.call(t, dm, "save", `{"text":"c"}`); err == nil || !strings.Contains(err.Error(), "Arnar already has 2") {
		t.Errorf("person cap: %v", err)
	}
	// An inferred memory that a person corrects becomes explicit.
	if _, err := h.db.Exec(`UPDATE memories SET source = 'inferred' WHERE body = 'a'`); err != nil {
		t.Fatal(err)
	}
	if p := h.prompt(t, dm); !strings.Contains(p, "(2026-12-07, inferred): a") {
		t.Errorf("prompt doesn't mark inferred:\n%s", p)
	}
	h.must(t, dm, "update", fmt.Sprintf(`{"id":%d,"text":"A"}`, h.idOf(t, "a")))
	if h.count(t, "body = 'A' AND source = 'explicit'") != 1 {
		t.Error("update didn't mark the memory explicit")
	}
}

func (h *harness) idOf(t *testing.T, body string) int64 {
	t.Helper()
	var id int64
	if err := h.db.QueryRow(`SELECT id FROM memories WHERE body = ?`, body).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestJobOnlyWithModel(t *testing.T) {
	if jobs := newHarness(t, "").m.Jobs(); len(jobs) != 0 {
		t.Errorf("jobs without consolidate_model: %v", jobs)
	}
	jobs := newHarness(t, "consolidate_model: cheap\nconsolidate_at: \"04:15\"\n").m.Jobs()
	if len(jobs) != 1 || jobs[0].Name != "memory.consolidate" || jobs[0].Daily != "04:15" || jobs[0].Validate() != nil {
		t.Errorf("jobs = %+v", jobs)
	}
}

func TestConsolidateDirectChat(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, "consolidate_model: cheap\n")
	dm := h.dm(h.arnar)
	h.must(t, dm, "save", `{"text":"Arnar works at Marel"}`)                   // 1 explicit
	h.must(t, dm, "save", `{"text":"The plumber is Jón","scope":"household"}`) // 2 household
	h.must(t, h.dm(h.leo), "save", `{"text":"Leo likes dinosaurs"}`)           // 3 Leo's
	if _, err := h.db.Exec(`INSERT INTO memories (scope, person_id, body, source, created_at, updated_at)
		VALUES ('person', ?, 'Arnar drinks coffee', 'inferred', 'x', 'x')`, h.arnar.ID); err != nil { // 4 inferred
		t.Fatal(err)
	}
	h.log(t, dm.Conversation, "assistant", &h.arnar, "I started at Controlant this week. I've switched to tea, by the way")
	h.log(t, dm.Conversation, "assistant", nil, "Congrats on the new job!")
	h.log(t, dm.Conversation, "assistant", &h.arnar, "and I don't like mushrooms")

	var user string
	h.model.JSON = func(model string, msgs []llm.Message, schema string) (string, error) {
		if model != "cheap" || schema != "memory_operations" {
			t.Errorf("model %s schema %s", model, schema)
		}
		user = msgs[1].Content
		return `{"operations":[
			{"op":"update","id":1,"text":"Arnar works at Controlant since December 2026"},
			{"op":"delete","id":4,"text":""},
			{"op":"add","id":0,"text":"Arnar drinks tea"},
			{"op":"add","id":0,"text":"Arnar dislikes mushrooms"},
			{"op":"add","id":0,"text":"arnar  DISLIKES mushrooms"},
			{"op":"add","id":0,"text":"The plumber is Jón"},
			{"op":"update","id":2,"text":"The plumber is Siggi"},
			{"op":"delete","id":3,"text":""},
			{"op":"add","id":0,"text":""}
		]}`, nil
	}
	if err := h.m.Consolidate(ctx); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"Today is Monday 2026-12-07.", "Arnar (adult), Leo (child)", "private chat with Arnar",
		"1 (2026-12-07): Arnar works at Marel", "4 (", "inferred): Arnar drinks coffee",
		"reference only", "- The plumber is Jón",
		"] Arnar: I started at Controlant", "] bodi: Congrats", "] Arnar: and I don't like mushrooms",
	} {
		if !strings.Contains(user, want) {
			t.Errorf("prompt missing %q:\n%s", want, user)
		}
	}
	if strings.Contains(user, "dinosaurs") {
		t.Errorf("prompt shows Leo's memory:\n%s", user)
	}

	// Applied: the update (now inferred), the inferred delete, two new
	// person memories. Dropped: the duplicate, the household repeat, the
	// household update, Leo's delete, the empty add.
	if h.count(t, "id = 1 AND body = 'Arnar works at Controlant since December 2026' AND source = 'inferred'") != 1 {
		t.Error("explicit memory not updated")
	}
	if h.count(t, "id = 4") != 0 {
		t.Error("inferred memory not deleted")
	}
	if n := h.count(t, "scope = 'person' AND person_id = ? AND source = 'inferred' AND saved_by IS NULL AND conversation_id = ? AND profile = 'assistant' AND body IN ('Arnar drinks tea', 'Arnar dislikes mushrooms')",
		h.arnar.ID, dm.Conversation.ID); n != 2 {
		t.Errorf("added %d, want 2", n)
	}
	if h.count(t, "1") != 5 || h.count(t, "id = 2 AND body = 'The plumber is Jón'") != 1 || h.count(t, "id = 3") != 1 {
		t.Error("an operation outside the chat's scope was applied")
	}
	var runs int
	_ = h.db.QueryRow(`SELECT COUNT(*) FROM agent_runs WHERE kind = 'memory.consolidate' AND outcome = 'ok' AND conversation_id = ?`, dm.Conversation.ID).Scan(&runs)
	if runs != 1 {
		t.Errorf("runs = %d", runs)
	}

	// Nothing new: no model call.
	calls := len(h.model.Calls)
	if err := h.m.Consolidate(ctx); err != nil {
		t.Fatal(err)
	}
	if len(h.model.Calls) != calls {
		t.Error("model called without new messages")
	}

	// Only the bot spoke since: the cursor moves without a call.
	h.log(t, dm.Conversation, "assistant", nil, "⏰ call mum")
	if err := h.m.Consolidate(ctx); err != nil {
		t.Fatal(err)
	}
	if len(h.model.Calls) != calls {
		t.Error("model called for the bot's own messages")
	}

	// An explicit memory is never deleted by the job.
	h.log(t, dm.Conversation, "assistant", &h.arnar, "I don't work anymore")
	h.model.JSON = func(string, []llm.Message, string) (string, error) {
		return fmt.Sprintf(`{"operations":[{"op":"delete","id":%d,"text":""},{"op":"delete","id":1,"text":""}]}`, h.idOf(t, "Arnar drinks tea")), nil
	}
	if err := h.m.Consolidate(ctx); err != nil {
		t.Fatal(err)
	}
	if h.count(t, "body = 'Arnar drinks tea'") != 0 || h.count(t, "id = 1") != 0 {
		// id 1 became inferred when the job reworded it, so it may go.
		t.Error("inferred memories not deleted")
	}
	h.must(t, dm, "save", `{"text":"Arnar is retired"}`)
	h.log(t, dm.Conversation, "assistant", &h.arnar, "not retired after all")
	h.model.JSON = func(string, []llm.Message, string) (string, error) {
		return fmt.Sprintf(`{"operations":[{"op":"delete","id":%d,"text":""}]}`, h.idOf(t, "Arnar is retired")), nil
	}
	if err := h.m.Consolidate(ctx); err != nil {
		t.Fatal(err)
	}
	if h.count(t, "body = 'Arnar is retired'") != 1 {
		t.Error("the job deleted an explicit memory")
	}
}

func TestConsolidateGroupAndFailures(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, "consolidate_model: cheap\n")
	h.must(t, h.inGroup(h.arnar), "save", `{"text":"Arnar is off sugar"}`) // person memory said in the group
	h.must(t, h.dm(h.arnar), "save", `{"text":"Arnar's secret"}`)
	h.log(t, h.group, "family", &h.arnar, "We're at grandma's every other Sunday")
	h.log(t, chat.GroupConversation("matur"), "meals", &h.arnar, "I hate kale") // profile without memory tools

	h.model.JSON = func(_ string, msgs []llm.Message, _ string) (string, error) {
		return "", errors.New("provider down")
	}
	if err := h.m.Consolidate(ctx); err == nil || !strings.Contains(err.Error(), "provider down") {
		t.Fatalf("err = %v", err)
	}
	var cursors int
	_ = h.db.QueryRow(`SELECT COUNT(*) FROM memory_cursors`).Scan(&cursors)
	if cursors != 0 {
		t.Error("cursor moved after a failed call")
	}

	var user string
	h.model.JSON = func(_ string, msgs []llm.Message, _ string) (string, error) {
		user = msgs[1].Content
		return `{"operations":[{"op":"add","id":0,"text":"The family visits grandma every other Sunday"},
			{"op":"add","id":0,"text":"Arnar is off sugar"}]}`, nil
	}
	if err := h.m.Consolidate(ctx); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(user, "group chat") || !strings.Contains(user, "- Arnar is off sugar") || strings.Contains(user, "secret") || strings.Contains(user, "kale") {
		t.Errorf("group prompt:\n%s", user)
	}
	if h.count(t, "scope = 'household' AND body = 'The family visits grandma every other Sunday' AND conversation_id = ?", h.group.ID) != 1 {
		t.Error("household memory not added")
	}
	if h.count(t, "body = 'Arnar is off sugar'") != 1 {
		t.Error("reference memory added again")
	}
	_ = h.db.QueryRow(`SELECT COUNT(*) FROM memory_cursors WHERE conversation_id = 'group:matur'`).Scan(&cursors)
	if cursors != 0 {
		t.Error("a conversation without memory tools was read")
	}
}

func TestConsolidateBacklogInBatches(t *testing.T) {
	h := newHarness(t, "consolidate_model: cheap\n")
	conv := h.dm(h.arnar).Conversation
	for i := range batchSize*maxBatches + 5 {
		h.log(t, conv, "assistant", &h.arnar, fmt.Sprintf("message %d", i))
	}
	h.model.JSON = func(string, []llm.Message, string) (string, error) { return `{"operations":[]}`, nil }
	if err := h.m.Consolidate(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(h.model.Calls) != maxBatches {
		t.Errorf("calls = %d, want %d", len(h.model.Calls), maxBatches)
	}
	if err := h.m.Consolidate(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(h.model.Calls) != maxBatches+1 || !strings.Contains(h.model.LastCall().Messages[1].Content, "message 2004") {
		t.Errorf("calls = %d; the rest of the backlog should follow the next night", len(h.model.Calls))
	}
}
