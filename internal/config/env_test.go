package config

import (
	"strings"
	"testing"
	"time"
)

func TestEnvSubstitution(t *testing.T) {
	t.Setenv("BOT_NUMBER", "+3540000000")
	t.Setenv("ARNAR_ID", "+3541111111")
	t.Setenv("ARNAR_ACI", "0d2f5a1e-7c0b-4c4e-9f6a-1b2c3d4e5f60")
	t.Setenv("MATUR_GROUP", "R1JPVVA=")
	t.Setenv("RATE", "120")
	t.Setenv("EMPTY", "")
	t.Setenv("TRICKY", "x\n  injected: true")
	cfg, err := load(t, `
chat: {transport: signal}
signal:
  account: ${BOT_NUMBER}
household:
  members:
    - name: Arnar
      chat_id: ${ARNAR_ID}
      notes: "${TRICKY}"
    - name: Ally
      chat_id: ${ARNAR_ACI}
    - name: Leo
      role: child
      notes: costs $5, literal $${NOT_A_VAR} and ${EMPTY:-fallback}
profiles:
  - name: meals
    conversations: ["group:${MATUR_GROUP}"]
    prompt: "Plain $dollar and ${UNSET_WITH_EMPTY_DEFAULT:-} stay fine."
modules:
  meals:
    norish:
      requests_per_hour: ${RATE}
      sync_interval: ${SYNC:-45m}
  ${NOT_EXPANDED_KEY}: {}
`)
	if err != nil {
		t.Fatal(err)
	}
	m := cfg.Household.Members
	if cfg.Signal.Account != "+3540000000" || m[0].ChatID != "+3541111111" || m[1].ChatID != "0d2f5a1e-7c0b-4c4e-9f6a-1b2c3d4e5f60" {
		t.Errorf("account=%q chat_ids=%q %q", cfg.Signal.Account, m[0].ChatID, m[1].ChatID)
	}
	if m[0].Notes != "x\n  injected: true" {
		t.Errorf("value with YAML syntax = %q", m[0].Notes)
	}
	if m[2].Notes != "costs $5, literal ${NOT_A_VAR} and fallback" {
		t.Errorf("notes = %q", m[2].Notes)
	}
	if got := strings.Join(cfg.GroupIDs(), ","); got != "R1JPVVA=" {
		t.Errorf("groups = %s", got)
	}
	if cfg.Profiles[0].Prompt != "Plain $dollar and  stay fine." {
		t.Errorf("prompt = %q", cfg.Profiles[0].Prompt)
	}
	if _, ok := cfg.Modules["${NOT_EXPANDED_KEY}"]; !ok {
		t.Errorf("map keys must not be expanded: %v", cfg.Modules)
	}
	// Module sections are decoded later from the expanded tree: values
	// must be re-typed so ints and durations still decode.
	var meals struct {
		Norish struct {
			RequestsPerHour int           `yaml:"requests_per_hour"`
			SyncInterval    time.Duration `yaml:"sync_interval"`
		} `yaml:"norish"`
	}
	node := cfg.Modules["meals"]
	if err := node.Decode(&meals); err != nil {
		t.Fatal(err)
	}
	if meals.Norish.RequestsPerHour != 120 || meals.Norish.SyncInterval != 45*time.Minute {
		t.Errorf("meals = %+v", meals)
	}
}

func TestEnvSubstitutionMissing(t *testing.T) {
	_, err := load(t, `
signal:
  account: ${NOPE_ONE}
household:
  members: [{name: Arnar, chat_id: "${NOPE_TWO}"}]
`)
	// load prepends a data_dir line, so YAML lines are shifted by one.
	if err == nil || !strings.Contains(err.Error(), "NOPE_ONE (line 4)") || !strings.Contains(err.Error(), "NOPE_TWO (line 6)") {
		t.Fatalf("err = %v", err)
	}
}
