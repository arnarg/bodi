package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func load(t *testing.T, body string) (*Config, error) {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "bodi.yaml")
	if err := os.WriteFile(p, []byte("data_dir: "+dir+"\n"+body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "assistant.md"), []byte("You help Arnar."), 0o600); err != nil {
		t.Fatal(err)
	}
	return Load(p)
}

func TestLoadProfiles(t *testing.T) {
	cfg, err := load(t, `
household:
  members: [{name: Arnar}, {name: Leo, role: child}]
profiles:
  - name: meals
    conversations: ["group:R1JPVVA=", "group:other"]
    tools: ["meals.*"]
  - name: arnar
    conversations: ["dm:arnar"]
    prompt_file: assistant.md
  - name: assistant
    conversations: ["dm:*"]
    images: 0
modules:
  meals: {diet: vegan}
  memory:
`)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(cfg.GroupIDs(), ","); got != "R1JPVVA=,other" {
		t.Errorf("groups = %s", got)
	}
	if cfg.Profiles[1].Prompt != "You help Arnar." || cfg.Profiles[0].History != 40 || cfg.Profiles[0].MaxSteps != 8 {
		t.Errorf("profiles = %+v", cfg.Profiles)
	}
	if *cfg.Profiles[0].Images != 4 || *cfg.Profiles[2].Images != 0 {
		t.Errorf("images = %d, %d; want default 4 and explicit 0", *cfg.Profiles[0].Images, *cfg.Profiles[2].Images)
	}
	if _, ok := cfg.Modules["memory"]; !ok {
		t.Error("empty module section should still enable the module")
	}
	if cfg.Signal.ConfigDir != filepath.Join(cfg.DataDir, "signal-cli") {
		t.Errorf("signal config dir = %s", cfg.Signal.ConfigDir)
	}
}

func TestValidation(t *testing.T) {
	_, err := load(t, `
chat: {transport: signal}
bot_aliases: ["Bo di", ""]
household:
  members: [{name: Arnar, allergies: [kryptonite]}, {name: arnar}]
profiles:
  - name: a
    conversations: ["group:x", "dm:Nobody", "chat:y", "group:*"]
    reply: sometimes
    trigger_reaction: robot
  - name: a
    conversations: ["group:x"]
  - conversations: ["dm:*"]
`)
	if err == nil {
		t.Fatal("expected errors")
	}
	for _, want := range []string{
		`unknown allergen "kryptonite"`,
		`duplicate name "arnar"`,
		`no household member named "Nobody"`,
		`conversation "chat:y"`,
		`groups must be named explicitly`,
		`reply "sometimes"`,
		`trigger_reaction "robot": want an emoji`,
		`bot_aliases: "Bo di": want one word`,
		`bot_aliases: "": want one word`,
		`duplicate name "a"`,
		`"group:x" is already bound to profile a`,
		`profiles[2]: name is required`,
		`signal.account is required`,
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in:\n%v", want, err)
		}
	}
}

func TestTranscribeDefaultsToTheChatAPI(t *testing.T) {
	cfg, err := load(t, `
llm:
  base_url: https://chat.example/v1
  transcribe: {model: stt}
`)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.LLM.TranscribeURL(); got != "https://chat.example/v1" {
		t.Errorf("transcribe url = %s", got)
	}
	if got := cfg.LLM.TranscribeAPIKeyEnv(); got != LLMAPIKeyEnv {
		t.Errorf("transcribe key env = %s", got)
	}

	cfg, err = load(t, `
llm:
  base_url: https://chat.example/v1
  transcribe: {base_url: https://audio.example/v1, api_key_env: AUDIO_KEY, model: stt}
`)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.LLM.TranscribeURL() != "https://audio.example/v1" || cfg.LLM.TranscribeAPIKeyEnv() != "AUDIO_KEY" {
		t.Errorf("transcribe = %s, %s", cfg.LLM.TranscribeURL(), cfg.LLM.TranscribeAPIKeyEnv())
	}
}

func TestTranscribeUpload(t *testing.T) {
	cfg, err := load(t, "llm:\n  transcribe: {model: stt}\n")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.LLM.Transcribe.Upload != UploadJSON {
		t.Errorf("default upload = %q, want json", cfg.LLM.Transcribe.Upload)
	}
	cfg, err = load(t, "llm:\n  transcribe: {model: stt, upload: multipart}\n")
	if err != nil || cfg.LLM.Transcribe.Upload != UploadMultipart {
		t.Errorf("upload = %v, %v", cfg, err)
	}
	if _, err := load(t, "llm:\n  transcribe: {model: stt, upload: form}\n"); err == nil || !strings.Contains(err.Error(), "llm.transcribe.upload") {
		t.Errorf("err = %v, want an upload error", err)
	}
}

func TestLLMAPI(t *testing.T) {
	cfg, err := load(t, "")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.LLM.API != APIChatCompletions {
		t.Errorf("default api = %q, want chat_completions", cfg.LLM.API)
	}
	cfg, err = load(t, "llm:\n  api: responses\n")
	if err != nil || cfg.LLM.API != APIResponses {
		t.Errorf("api = %v, %v", cfg, err)
	}
	if _, err := load(t, "llm:\n  api: completions\n"); err == nil || !strings.Contains(err.Error(), "llm.api") {
		t.Errorf("err = %v, want an api error", err)
	}
}

func TestProfileRules(t *testing.T) {
	cfg, err := load(t, `
household:
  members: [{name: Arnar}]
profiles:
  - name: meals
    conversations: ["group:g"]
    rules:
      - Keep suggestions to our norish collection.
      - text: When someone posts a recipe link, offer to import it.
        match: {link_hosts: [allrecipes.com], keywords: [recipe]}
        per_hour: 5
      - text: When Arnar sends a photo, describe it.
        match: {from: arnar, attachment: image}
`)
	if err != nil {
		t.Fatal(err)
	}
	rs := cfg.Profiles[0].Rules
	if len(rs) != 3 || rs[0].Text != "Keep suggestions to our norish collection." || rs[0].Match != nil {
		t.Fatalf("rules = %+v", rs)
	}
	if m := rs[1].Match; m == nil || !m.FromAnyone() || m.LinkHosts[0] != "allrecipes.com" || m.Keywords[0] != "recipe" || rs[1].PerHour != 5 {
		t.Errorf("rule 1 = %+v", rs[1])
	}
	if m := rs[2].Match; m == nil || m.FromAnyone() || m.Attachment != "image" {
		t.Errorf("rule 2 = %+v", rs[2])
	}

	for body, want := range map[string]string{
		`rules: [""]`:                                                  "text must be",
		`rules: [{text: x, per_hour: 3}]`:                              "per_hour needs a match",
		`rules: [{text: x, match: {from: Leo, regex: a}}]`:             "household member",
		`rules: [{text: x, match: {}}]`:                                "at least one of",
		`rules: [{text: x, match: {link_host: [a.com]}}]`:              `unknown key "link_host"`,
		`rules: [{txt: x}]`:                                            `unknown key "txt"`,
		`rules: [{text: x, match: {regex: "("}}]`:                      "regex",
		`rules: [{text: x, match: {attachment: image}, per_hour: -1}]`: "per_hour",
	} {
		_, err := load(t, "household: {members: [{name: Arnar}]}\nprofiles:\n  - name: p\n    conversations: [\"group:g\"]\n    "+body+"\n")
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", body, err, want)
		}
	}
}
