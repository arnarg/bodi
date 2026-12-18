// Package config loads bodi's YAML configuration. Secrets never live in the
// file: they come from the environment (BODI_* variables), which the NixOS
// module fills from an EnvironmentFile.
//
// The file has a core part (household, LLM, transport, profiles) and one
// opaque section per enabled module under `modules:`; each module decodes
// and validates its own section (docs/design.md §6).
package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/creasty/defaults"
	"gopkg.in/yaml.v3"

	"github.com/arnarg/bodi/internal/domain"
	"github.com/arnarg/bodi/internal/rulematch"
)

// LLMAPIKeyEnv holds the LLM API key.
const LLMAPIKeyEnv = "BODI_LLM_API_KEY"

type Config struct {
	DataDir    string `default:"data" yaml:"data_dir"`
	ListenAddr string `default:"127.0.0.1:8091" yaml:"listen_addr"` // /healthz only
	Timezone   string `default:"Local" yaml:"timezone"`
	// BotName is how the bot refers to itself and how console users
	// @-mention it. On Signal the visible name is the account's profile name.
	BotName string `default:"bodi" yaml:"bot_name"`
	// BotAliases are other spellings of the bot's name. A voice message
	// in a group that calls the bot by name (or alias) in its first words
	// is treated as addressed to it; list how transcription spells the
	// name (e.g. Bodhi). Accents and case don't matter, so "Boði" also
	// covers "bodi" and "Bóði".
	BotAliases []string `yaml:"bot_aliases"`

	Household Household `yaml:"household"`
	LLM       LLM       `yaml:"llm"`
	Chat      Chat      `yaml:"chat"`
	Signal    Signal    `yaml:"signal"`
	Profiles  []Profile `yaml:"profiles"`
	// Modules maps module name → its raw config section. A module is
	// enabled when its key is present (an empty section is fine).
	Modules map[string]yaml.Node `yaml:"modules"`
}

// Household seeds persons on startup, matched by name and updated from
// config. Persons are shared by every profile and module.
type Household struct {
	Members []Member `yaml:"members"`
}

type Member struct {
	Name      string   `yaml:"name"`
	Role      string   `default:"adult" yaml:"role"`
	Birthdate string   `yaml:"birthdate"` // YYYY-MM-DD
	ChatID    string   `yaml:"chat_id"`   // Signal ACI or +number; console name in console mode
	NorishID  string   `yaml:"norish_user_id"`
	Notes     string   `yaml:"notes"`
	Allergies []string `yaml:"allergies"` // allergen families, see domain.Allergens
	Diet      string   `yaml:"diet"`      // optional personal diet (stricter than the household's)
}

type LLM struct {
	BaseURL string `default:"https://openrouter.ai/api/v1" yaml:"base_url"`
	// API is the endpoint the chat models are called on: chat_completions
	// (POST /chat/completions) or responses (POST /responses, OpenAI's
	// Responses API). It covers every model under llm and modules (notice,
	// memory and meals models too), not transcription.
	API string `default:"chat_completions" yaml:"api"`
	// Model is the default chat model for profiles that don't set one
	// (OpenRouter ids are "vendor/model").
	Model string `yaml:"model"`
	// NoticeModel words module notices (a reminder going off, a snooze
	// confirmed) in the voice of the conversation's profile. Default: the
	// profile's model. A small, fast model is enough.
	NoticeModel string `yaml:"notice_model"`
	// Transcribe turns voice messages into text for the chat model.
	Transcribe Transcribe `yaml:"transcribe"`
}

// Transcribe is the model that transcribes voice messages (once; the
// transcript is kept in the message log), called on the API's
// /audio/transcriptions endpoint. It may live on another API than the chat
// models, since not every API has transcription models.
type Transcribe struct {
	// BaseURL defaults to llm.base_url.
	BaseURL string `yaml:"base_url"`
	// APIKeyEnv names the environment variable holding this API's key;
	// default BODI_LLM_API_KEY.
	APIKeyEnv string `yaml:"api_key_env"`
	// Model is a transcription model, e.g.
	// mistralai/voxtral-mini-transcribe-3-0 (not a chat model). Empty: voice
	// messages are only described.
	Model string `yaml:"model"`
	// Upload is how the clip is sent: json (base64, OpenRouter's form) or
	// multipart (a file upload: OpenAI, CrispASR, whisper.cpp, LocalAI, …).
	Upload string `default:"json" yaml:"upload"`
}

// API values.
const (
	APIChatCompletions = "chat_completions"
	APIResponses       = "responses"
)

// Upload values.
const (
	UploadJSON      = "json"
	UploadMultipart = "multipart"
)

// TranscribeURL is the API the transcription model is called on.
func (l LLM) TranscribeURL() string {
	if l.Transcribe.BaseURL != "" {
		return l.Transcribe.BaseURL
	}
	return l.BaseURL
}

// TranscribeAPIKeyEnv is the environment variable holding the
// transcription API's key.
func (l LLM) TranscribeAPIKeyEnv() string {
	if l.Transcribe.APIKeyEnv != "" {
		return l.Transcribe.APIKeyEnv
	}
	return LLMAPIKeyEnv
}

type Chat struct {
	Transport string `default:"console" yaml:"transport"` // console | signal
}

type Signal struct {
	// Command is the signal-cli executable (the NixOS module sets a store path).
	Command string `default:"signal-cli" yaml:"command"`
	// ConfigDir is signal-cli's data directory (account keys: back it up).
	// Default: <data_dir>/signal-cli.
	ConfigDir string `yaml:"config_dir"`
	Account   string `yaml:"account"` // bot number, +354…
	// AcceptSyncMessages treats messages sent from the account's other
	// devices as incoming. Only for the linked-device test setup.
	AcceptSyncMessages bool `yaml:"accept_sync_messages"`
}

// Reply policies decide when a profile answers.
const (
	ReplyAddressed = "addressed" // only when @-mentioned, quote-replied, or in a direct chat
	ReplyAlways    = "always"    // every message (batched while a run is in progress)
	ReplyAuto      = "auto"      // every message reaches the model, which may answer NO_REPLY
)

// Profile binds conversations to an agent configuration.
type Profile struct {
	Name string `yaml:"name"`
	// Conversations are selectors: "group:<signal group id>",
	// "dm:<person name>" or "dm:*" (every direct chat not claimed by name).
	Conversations []string `yaml:"conversations"`
	// Prompt or PromptFile (relative to the config file) is the profile's
	// system prompt: its personality and job.
	Prompt     string `yaml:"prompt"`
	PromptFile string `yaml:"prompt_file"`
	Model      string `yaml:"model"` // default llm.model
	// Tools is the allowlist: exact names ("people.list"), module globs
	// ("meals.*") or "*". The model never sees any other tool.
	Tools     []string `yaml:"tools"`
	Reply     string   `yaml:"reply"`                 // default: addressed in groups, always in DMs
	History   int      `default:"40" yaml:"history"`  // recent messages included per run
	MaxSteps  int      `default:"8" yaml:"max_steps"` // model calls per run
	Strangers bool     `yaml:"allow_strangers"`       // answer senders not in household.members
	// Images is how many of the newest images in the history the model
	// sees per run (the rest are described in text). 0 for models without
	// image input. A pointer so an explicit 0 survives the defaults pass.
	Images *int `default:"4" yaml:"images"`
	// TriggerReaction is an emoji (e.g. 🤖) that addresses the bot: a
	// household member reacting with it to a message has the bot handle
	// that message as if it had @-mentioned it. Empty: reactions never
	// trigger a run.
	TriggerReaction string `yaml:"trigger_reaction"`
	// Rules are standing instructions for the profile's conversations,
	// shown in its system prompt above any rules added in chat
	// (docs/modules/rules.md). One with a match also wakes the bot for
	// matching messages nobody addressed to it.
	Rules []Rule `yaml:"rules"`
}

// MaxRuleText is the longest a rule's text may be.
const MaxRuleText = 500

// Rule is a profile rule: a string, or {text, match, per_hour}.
type Rule struct {
	Text  string     `yaml:"text"`
	Match *RuleMatch `yaml:"match"`
	// PerHour caps how often the rule may wake the bot in an hour;
	// 0 means rulematch.DefaultPerHour. Only with a match.
	PerHour int `yaml:"per_hour"`
}

// RuleMatch is a rule's matcher: which messages it wakes the bot for.
type RuleMatch struct {
	// From is "anyone" (the default) or a household member's name.
	From           string `yaml:"from"`
	rulematch.Spec `yaml:",inline"`
}

// FromAnyone reports whether the rule matches every member's messages.
func (m RuleMatch) FromAnyone() bool {
	return m.From == "" || strings.EqualFold(m.From, "anyone")
}

// UnmarshalYAML takes a plain string as a rule with only text.
func (r *Rule) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		return n.Decode(&r.Text)
	}
	// Typos in a rule would silently widen or disable it, so unknown keys
	// are errors here.
	if err := knownKeys(n, "text", "match", "per_hour"); err != nil {
		return err
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == "match" {
			if err := knownKeys(n.Content[i+1], "from", "link_hosts", "attachment", "keywords", "regex"); err != nil {
				return fmt.Errorf("match: %w", err)
			}
		}
	}
	type plain Rule
	var p plain
	if err := n.Decode(&p); err != nil {
		return err
	}
	*r = Rule(p)
	return nil
}

func knownKeys(n *yaml.Node, keys ...string) error {
	if n.Kind != yaml.MappingNode {
		return nil // Decode reports the type error
	}
	for i := 0; i < len(n.Content); i += 2 {
		if k := n.Content[i]; !slices.Contains(keys, k.Value) {
			return fmt.Errorf("line %d: unknown key %q (want %s)", k.Line, k.Value, strings.Join(keys, ", "))
		}
	}
	return nil
}

// Load reads path (a missing file means all defaults) and validates.
func Load(path string) (*Config, error) {
	var cfg Config
	if err := defaults.Set(&cfg); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read config: %w", err)
	}
	if err == nil {
		if err := parseWithEnv(data, &cfg); err != nil {
			return nil, fmt.Errorf("parse config: %w", err)
		}
		// Slice elements aren't covered by the top-level defaults pass.
		for i := range cfg.Household.Members {
			if err := defaults.Set(&cfg.Household.Members[i]); err != nil {
				return nil, err
			}
		}
		for i := range cfg.Profiles {
			if err := defaults.Set(&cfg.Profiles[i]); err != nil {
				return nil, err
			}
		}
	}
	if err := cfg.resolvePrompts(filepath.Dir(path)); err != nil {
		return nil, err
	}
	if cfg.Signal.ConfigDir == "" {
		cfg.Signal.ConfigDir = filepath.Join(cfg.DataDir, "signal-cli")
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(cfg.DataDir, 0o750); err != nil {
		return nil, fmt.Errorf("create data dir: %w", err)
	}
	return &cfg, nil
}

func (c *Config) resolvePrompts(base string) error {
	for i := range c.Profiles {
		p := &c.Profiles[i]
		if p.PromptFile == "" {
			continue
		}
		if p.Prompt != "" {
			return fmt.Errorf("profile %s: set prompt or prompt_file, not both", p.Name)
		}
		f := p.PromptFile
		if !filepath.IsAbs(f) {
			f = filepath.Join(base, f)
		}
		b, err := os.ReadFile(f)
		if err != nil {
			return fmt.Errorf("profile %s: %w", p.Name, err)
		}
		p.Prompt = string(b)
	}
	return nil
}

func (c *Config) validate() error {
	var errs []error
	for _, a := range c.BotAliases {
		if strings.TrimSpace(a) == "" || strings.ContainsFunc(strings.TrimSpace(a), unicode.IsSpace) {
			errs = append(errs, fmt.Errorf("bot_aliases: %q: want one word", a))
		}
	}
	seen := map[string]bool{}
	for _, m := range c.Household.Members {
		if m.Name == "" {
			errs = append(errs, errors.New("household.members: every member needs a name"))
			continue
		}
		key := strings.ToLower(m.Name)
		if seen[key] {
			errs = append(errs, fmt.Errorf("household.members: duplicate name %q", m.Name))
		}
		seen[key] = true
		if m.Role != string(domain.RoleAdult) && m.Role != string(domain.RoleChild) {
			errs = append(errs, fmt.Errorf("member %s: role %q: want adult or child", m.Name, m.Role))
		}
		if m.Birthdate != "" {
			if _, err := time.Parse(time.DateOnly, m.Birthdate); err != nil {
				errs = append(errs, fmt.Errorf("member %s: birthdate %q: want YYYY-MM-DD", m.Name, m.Birthdate))
			}
		}
		for _, a := range m.Allergies {
			if _, ok := domain.ParseAllergen(a); !ok {
				errs = append(errs, fmt.Errorf("member %s: unknown allergen %q", m.Name, a))
			}
		}
		if m.Diet != "" {
			if _, ok := domain.ParseDietLabel(m.Diet); !ok {
				errs = append(errs, fmt.Errorf("member %s: diet %q", m.Name, m.Diet))
			}
		}
	}

	names := map[string]bool{}
	claimed := map[string]string{}
	for i, p := range c.Profiles {
		if p.Name == "" {
			errs = append(errs, fmt.Errorf("profiles[%d]: name is required", i))
			continue
		}
		if names[p.Name] {
			errs = append(errs, fmt.Errorf("profiles: duplicate name %q", p.Name))
		}
		names[p.Name] = true
		if len(p.Conversations) == 0 {
			errs = append(errs, fmt.Errorf("profile %s: no conversations", p.Name))
		}
		for _, sel := range p.Conversations {
			key, err := ParseSelector(sel)
			if err != nil {
				errs = append(errs, fmt.Errorf("profile %s: %w", p.Name, err))
				continue
			}
			if key.Kind == SelectDM && key.Value != "*" && !seen[strings.ToLower(key.Value)] {
				errs = append(errs, fmt.Errorf("profile %s: %q: no household member named %q", p.Name, sel, key.Value))
			}
			k := key.String()
			if other, ok := claimed[k]; ok {
				errs = append(errs, fmt.Errorf("profile %s: %q is already bound to profile %s", p.Name, sel, other))
			}
			claimed[k] = p.Name
		}
		switch p.Reply {
		case "", ReplyAddressed, ReplyAlways, ReplyAuto:
		default:
			errs = append(errs, fmt.Errorf("profile %s: reply %q: want addressed, always or auto", p.Name, p.Reply))
		}
		if p.MaxSteps < 1 || p.MaxSteps > 32 {
			errs = append(errs, fmt.Errorf("profile %s: max_steps must be 1..32", p.Name))
		}
		if p.History < 0 || p.History > 500 {
			errs = append(errs, fmt.Errorf("profile %s: history must be 0..500", p.Name))
		}
		if strings.ContainsFunc(p.TriggerReaction, func(r rune) bool { return r < 0x80 }) {
			errs = append(errs, fmt.Errorf("profile %s: trigger_reaction %q: want an emoji", p.Name, p.TriggerReaction))
		}
		if p.Images != nil && (*p.Images < 0 || *p.Images > 16) {
			errs = append(errs, fmt.Errorf("profile %s: images must be 0..16", p.Name))
		}
		for j, r := range p.Rules {
			if err := r.validate(seen); err != nil {
				errs = append(errs, fmt.Errorf("profile %s: rules[%d]: %w", p.Name, j, err))
			}
		}
	}

	switch c.LLM.API {
	case APIChatCompletions, APIResponses:
	default:
		errs = append(errs, fmt.Errorf("llm.api %q: want chat_completions or responses", c.LLM.API))
	}
	switch c.LLM.Transcribe.Upload {
	case UploadJSON, UploadMultipart:
	default:
		errs = append(errs, fmt.Errorf("llm.transcribe.upload %q: want json or multipart", c.LLM.Transcribe.Upload))
	}
	switch c.Chat.Transport {
	case "console":
	case "signal":
		if c.Signal.Account == "" {
			errs = append(errs, errors.New("signal.account is required with chat.transport=signal"))
		}
	default:
		errs = append(errs, fmt.Errorf("chat.transport %q: want console or signal", c.Chat.Transport))
	}
	if _, err := time.LoadLocation(c.Timezone); err != nil {
		errs = append(errs, fmt.Errorf("timezone: %w", err))
	}
	return errors.Join(errs...)
}

func (r Rule) validate(members map[string]bool) error {
	if t := strings.TrimSpace(r.Text); t == "" || len([]rune(t)) > MaxRuleText {
		return fmt.Errorf("text must be 1..%d characters", MaxRuleText)
	}
	if r.PerHour < 0 {
		return errors.New("per_hour must be at least 1")
	}
	if r.Match == nil {
		if r.PerHour != 0 {
			return errors.New("per_hour needs a match")
		}
		return nil
	}
	if !r.Match.FromAnyone() && !members[strings.ToLower(r.Match.From)] {
		return fmt.Errorf("match.from %q: want anyone or a household member's name", r.Match.From)
	}
	if _, err := r.Match.Spec.Normalize(); err != nil {
		return fmt.Errorf("match: %w", err)
	}
	return nil
}

// Selector kinds.
const (
	SelectGroup = "group"
	SelectDM    = "dm"
)

// Selector is a parsed profile conversation selector.
type Selector struct {
	Kind  string // group | dm
	Value string // group id, person name, or "*"
}

func (s Selector) String() string {
	if s.Kind == SelectDM {
		return s.Kind + ":" + strings.ToLower(s.Value)
	}
	return s.Kind + ":" + s.Value
}

// ParseSelector parses "group:<id>", "dm:<name>" or "dm:*".
func ParseSelector(s string) (Selector, error) {
	kind, val, ok := strings.Cut(s, ":")
	val = strings.TrimSpace(val)
	if !ok || val == "" || (kind != SelectGroup && kind != SelectDM) {
		return Selector{}, fmt.Errorf("conversation %q: want group:<id>, dm:<person> or dm:*", s)
	}
	if kind == SelectGroup && val == "*" {
		return Selector{}, fmt.Errorf("conversation %q: groups must be named explicitly", s)
	}
	return Selector{Kind: kind, Value: val}, nil
}

// DBPath is the SQLite file inside DataDir.
func (c *Config) DBPath() string { return filepath.Join(c.DataDir, "bodi.db") }

// Location is the household timezone.
func (c *Config) Location() *time.Location {
	loc, _ := time.LoadLocation(c.Timezone) // validated in Load
	return loc
}

// GroupIDs lists every group id bound by a profile, in config order.
func (c *Config) GroupIDs() []string {
	var out []string
	for _, p := range c.Profiles {
		for _, sel := range p.Conversations {
			if s, err := ParseSelector(sel); err == nil && s.Kind == SelectGroup {
				out = append(out, s.Value)
			}
		}
	}
	return out
}

// LLMAPIKey returns the LLM API key from the environment.
func LLMAPIKey() (string, error) { return Secret(LLMAPIKeyEnv) }

// Secret returns a non-empty environment variable.
func Secret(env string) (string, error) {
	if v := strings.TrimSpace(os.Getenv(env)); v != "" {
		return v, nil
	}
	return "", fmt.Errorf("%s is not set", env)
}
