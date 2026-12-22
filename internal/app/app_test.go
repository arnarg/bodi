package app

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/arnarg/bodi/internal/config"
	"github.com/arnarg/bodi/internal/llm"
	"github.com/arnarg/bodi/internal/llm/fake"
	"github.com/arnarg/bodi/internal/module"
	"github.com/arnarg/bodi/internal/sched"
)

const testConfig = `
data_dir: %s
listen_addr: 127.0.0.1:0
timezone: Atlantic/Reykjavik
household:
  members:
    - {name: Arnar, role: adult}
    - {name: Leo, role: child, birthdate: 2022-03-01, allergies: [peanut]}
llm:
  model: default-model
profiles:
  - name: meals
    conversations: ["group:matur"]
    prompt: You are the MEALS profile.
    model: meal-model
    tools: ["meals.*", "people.list"]
  - name: assistant
    conversations: ["dm:*"]
    prompt: You are the ASSISTANT profile.
    tools: ["memory.*", "people.whoami"]
modules:
  meals: {diet: vegetarian}
  memory:
`

// script is a fake model that behaves differently per profile and records
// what it was offered.
func script() *fake.Model {
	m := &fake.Model{}
	m.Func = func(model string, msgs []llm.Message, tools []llm.ToolSchema) (*llm.Response, error) {
		sys := msgs[0].Content
		last := msgs[len(msgs)-1]
		if last.Role == llm.RoleTool {
			who := "assistant"
			if strings.Contains(sys, "MEALS") {
				who = "meals"
			}
			return &llm.Response{Content: who + ": " + last.Content}, nil
		}
		var text string // the newest message from a person
		for i := len(msgs) - 1; i > 0; i-- {
			if msgs[i].Role == llm.RoleUser {
				text = msgs[i].Content
				break
			}
		}
		switch {
		case strings.Contains(sys, "MEALS") && strings.Contains(text, "dal"):
			return &llm.Response{ToolCalls: []llm.ToolCall{{ID: "1", Name: "meals__search_recipes", Arguments: `{"query":"dal"}`}}}, nil
		case strings.Contains(text, "remember"):
			return &llm.Response{ToolCalls: []llm.ToolCall{{ID: "2", Name: "memory__save", Arguments: `{"text":"Arnar likes tea"}`}}}, nil
		case strings.Contains(text, "vegan"):
			// A prompt-injected or confused model reaching for a tool the
			// assistant profile doesn't have.
			return &llm.Response{ToolCalls: []llm.ToolCall{{ID: "3", Name: "meals__set_diet", Arguments: `{"diet":"vegan"}`}}}, nil
		}
		return &llm.Response{Content: "ok"}, nil
	}
	return m
}

func TestEndToEndConsole(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "bodi.yaml")
	if err := os.WriteFile(cfgPath, []byte(fmt.Sprintf(testConfig, dir)), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BODI_NORISH_API_KEY", "")
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	in := strings.Join([]string{
		"hello everyone",         // group, not addressed: logged, no reply
		"@bodi any dal recipes?", // meals profile, uses its tool
		"@bodi ping",
		"/dm",
		"please remember I like tea", // assistant profile, person-scoped memory
		"make the household vegan",   // assistant can't reach meals.set_diet
		"/as Stranger",
		"hi", // not a household member
		"hi again",
	}, "\n") + "\n"
	var out bytes.Buffer
	model := script()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	a, err := New(context.Background(), cfg, Options{Term: IO{In: strings.NewReader(in), Out: &out}, LLM: model}, log)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if err := a.Serve(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{
		"meals: no recipes match", // tagged [matur] or not, depending on timing
		"pong 🏓",
		"bodi → Arnar: assistant: saved memory 1",
		`bodi → Arnar: assistant: error: there is no tool named "meals__set_diet"`,
		"bodi → Stranger: Hi! I only talk to members of my household.",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("output missing %q\n---\n%s", want, got)
		}
	}
	if n := strings.Count(got, "I only talk to members"); n != 1 {
		t.Errorf("stranger refused %d times, want once", n)
	}

	// Each profile saw only its own tools and its own model.
	offered := map[string][]string{}
	for _, c := range model.Calls {
		for _, tl := range c.Tools {
			offered[c.Model] = append(offered[c.Model], tl.Name)
		}
	}
	if g := strings.Join(dedup(offered["meal-model"]), ","); g != "meals__get_recipe,meals__search_recipes,meals__set_diet,meals__status,people__list" {
		t.Errorf("meals profile offered %s", g)
	}
	if g := strings.Join(dedup(offered["default-model"]), ","); g != "memory__forget,memory__list,memory__save,memory__update,people__whoami" {
		t.Errorf("assistant profile offered %s", g)
	}

	ctx := context.Background()
	var diet string
	if _, err := a.Store.Setting(ctx, "meals.diet", &diet); err != nil || diet != "vegetarian" {
		t.Errorf("diet = %q, %v: the assistant must not be able to change it", diet, err)
	}
	var mems int
	if err := a.DB.QueryRow(`SELECT COUNT(*) FROM memories m JOIN persons p ON p.id = m.person_id
		WHERE p.name = 'Arnar' AND m.scope = 'person' AND m.source = 'explicit' AND m.profile = 'assistant'`).Scan(&mems); err != nil || mems != 1 {
		t.Errorf("memories for Arnar = %d, %v", mems, err)
	}
	// The stranger's DM is not logged; the unaddressed group message is.
	var strangers, group int
	_ = a.DB.QueryRow(`SELECT COUNT(*) FROM messages WHERE conversation_id = 'direct:Stranger'`).Scan(&strangers)
	_ = a.DB.QueryRow(`SELECT COUNT(*) FROM messages WHERE conversation_id = 'group:matur' AND body = 'hello everyone' AND profile = 'meals'`).Scan(&group)
	if strangers != 0 || group != 1 {
		t.Errorf("logged stranger=%d group=%d", strangers, group)
	}
	var runs int
	_ = a.DB.QueryRow(`SELECT COUNT(*) FROM agent_runs WHERE kind = 'chat' AND outcome = 'ok'`).Scan(&runs)
	if runs != 3 {
		t.Errorf("agent runs = %d, want 3", runs)
	}

	// The meals profile's system prompt carries core and module context.
	var mealSys string
	for _, c := range model.Calls {
		if c.Model == "meal-model" {
			mealSys = c.Messages[0].Content
		}
	}
	for _, want := range []string{"You are the MEALS profile.", `group chat "matur"`, "Leo (child, 4); allergic to peanut", "## meals", "household diet is vegetarian"} {
		if !strings.Contains(mealSys, want) {
			t.Errorf("meals system prompt missing %q:\n%s", want, mealSys)
		}
	}
	if !strings.Contains(a.Tools(), "✎ meals.set_diet") {
		t.Errorf("tools listing:\n%s", a.Tools())
	}
}

func TestUnknownToolPatternFailsStartup(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "bodi.yaml")
	bad := strings.Replace(fmt.Sprintf(testConfig, dir), `"memory.*"`, `"memories.*"`, 1)
	if err := os.WriteFile(cfgPath, []byte(bad), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = New(context.Background(), cfg, Options{LLM: script()}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err == nil || !strings.Contains(err.Error(), `profile assistant: tool pattern "memories.*" matches no tool`) {
		t.Fatalf("err = %v", err)
	}
}

func TestWebModuleWired(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "bodi.yaml")
	body := fmt.Sprintf(testConfig, dir)
	body = strings.Replace(body, `"memory.*", "people.whoami"`, `"memory.*", "people.whoami", "web.*"`, 1)
	body = strings.Replace(body, "  memory:\n", "  memory:\n  web:\n", 1)
	if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BODI_JINA_API_KEY", "")
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	a, err := New(context.Background(), cfg, Options{LLM: script()}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	profiles := a.Router.UsingModule("web")
	if len(profiles) != 1 || profiles[0].Name != "assistant" || !profiles[0].Tools.Has("web.search") || !profiles[0].Tools.Has("web.fetch") {
		t.Fatalf("web profiles = %+v", profiles)
	}
	var searchCheck *module.Check
	for _, check := range a.Check(context.Background()) {
		if check.Name == "web search" {
			c := check
			searchCheck = &c
		}
	}
	if searchCheck == nil || !searchCheck.Skip {
		t.Errorf("web search check = %+v, want skipped without an API key", searchCheck)
	}
}

func dedup(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

func TestNotesModuleRenamed(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "bodi.yaml")
	old := strings.Replace(fmt.Sprintf(testConfig, dir), "  memory:\n", "  notes:\n", 1)
	if err := os.WriteFile(cfgPath, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = New(context.Background(), cfg, Options{LLM: script()}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err == nil || !strings.Contains(err.Error(), "now modules.memory") {
		t.Fatalf("err = %v", err)
	}
}

func TestTranscriberClient(t *testing.T) {
	newApp := func(t *testing.T, transcribe string) *App {
		t.Helper()
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "bodi.yaml")
		body := strings.Replace(fmt.Sprintf(testConfig, dir), "  model: default-model\n", "  model: default-model\n"+transcribe, 1)
		if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.Load(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		a, err := New(context.Background(), cfg, Options{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { a.Close() })
		return a
	}
	check := func(a *App) module.Check {
		for _, c := range a.Check(context.Background()) {
			if c.Name == "transcribe" {
				return c
			}
		}
		t.Fatal("no transcribe check")
		return module.Check{}
	}
	t.Setenv(config.LLMAPIKeyEnv, "chat-key")
	t.Setenv("AUDIO_KEY", "")

	if a := newApp(t, ""); a.Bot.Transcriber != nil || !check(a).Skip {
		t.Errorf("without a model: transcriber %v, check %+v", a.Bot.Transcriber, check(a))
	}
	if a := newApp(t, "  transcribe: {model: stt}\n"); a.Bot.Transcriber == nil || a.Bot.TranscribeModel != "stt" || check(a).Info != "stt at https://openrouter.ai/api/v1, json upload" {
		t.Errorf("chat API: transcriber %v, check %+v", a.Bot.Transcriber, check(a))
	}
	// A local server needs no key; the chat API does.
	a := newApp(t, "  transcribe: {base_url: http://localhost:8080/v1, api_key_env: AUDIO_KEY, model: stt, upload: multipart}\n")
	if c := check(a); a.Bot.Transcriber == nil || !c.OK || c.Info != "stt at http://localhost:8080/v1, multipart upload, no API key" {
		t.Errorf("own API without a key: transcriber %v, check %+v", a.Bot.Transcriber, c)
	}
	t.Setenv("AUDIO_KEY", "audio-key")
	a = newApp(t, "  transcribe: {base_url: https://audio.example/v1, api_key_env: AUDIO_KEY, model: stt}\n")
	if c := check(a); a.Bot.Transcriber == nil || !c.OK || c.Info != "stt at https://audio.example/v1, json upload" {
		t.Errorf("own API: transcriber %v, check %+v", a.Bot.Transcriber, c)
	}
	t.Setenv(config.LLMAPIKeyEnv, "")
	a = newApp(t, "  transcribe: {model: stt}\n")
	if c := check(a); a.Bot.Transcriber != nil || !c.Skip || !strings.Contains(c.Info, config.LLMAPIKeyEnv) {
		t.Errorf("chat API without a key: transcriber %v, check %+v", a.Bot.Transcriber, c)
	}
}

func TestRulesModuleIsWired(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "bodi.yaml")
	body := strings.Replace(fmt.Sprintf(testConfig, dir), `tools: ["meals.*", "people.list"]`, `tools: ["meals.*", "people.list", "rules.*"]`, 1) + "  rules: {per_hour: 5}\n"
	if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BODI_NORISH_API_KEY", "")
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	a, err := New(context.Background(), cfg, Options{LLM: script()}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if a.Bot.Triggerers["rules"] == nil || a.Bot.Reactors["rules"] == nil || a.Bot.Prompters["rules"] == nil {
		t.Fatalf("rules module not wired: triggerers=%v reactors=%v", a.Bot.Triggerers, a.Bot.Reactors)
	}
	for _, want := range []string{"✎ rules.add", "rules.list", "✎ rules.set_limit", "✎ rules.remove"} {
		if !strings.Contains(a.Tools(), want) {
			t.Errorf("tools listing lacks %s:\n%s", want, a.Tools())
		}
	}
	if !slices.ContainsFunc(a.Scheduler.Jobs, func(j sched.Job) bool { return j.Name == "rules.expire" }) {
		t.Error("rules.expire not scheduled")
	}
}
