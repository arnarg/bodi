package profile

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/arnarg/bodi/internal/agent"
	"github.com/arnarg/bodi/internal/chat"
	"github.com/arnarg/bodi/internal/config"
	"github.com/arnarg/bodi/internal/domain"
)

func TestRoute(t *testing.T) {
	reg := agent.NewRegistry()
	noop := func(context.Context, agent.Env, json.RawMessage) (string, error) { return "", nil }
	for _, n := range []string{"meals.search", "notes.remember"} {
		if err := reg.Add(agent.Tool{Name: n, Run: noop}); err != nil {
			t.Fatal(err)
		}
	}
	cfg := &config.Config{LLM: config.LLM{Model: "default"}, Profiles: []config.Profile{
		{Name: "meals", Conversations: []string{"group:g1"}, Tools: []string{"meals.*"}, Model: "m"},
		{Name: "arnar", Conversations: []string{"dm:Arnar"}, Tools: []string{"*"}},
		{Name: "assistant", Conversations: []string{"dm:*"}, Reply: config.ReplyAuto},
	}}
	r, err := Build(cfg, reg)
	if err != nil {
		t.Fatal(err)
	}
	arnar := &domain.Person{Name: "arnar"}
	leo := &domain.Person{Name: "Leo"}
	cases := []struct {
		conv   chat.Conversation
		person *domain.Person
		want   string
	}{
		{chat.GroupConversation("g1"), arnar, "meals"},
		{chat.GroupConversation("g2"), arnar, ""},
		{chat.DirectConversation("u-arnar"), arnar, "arnar"},
		{chat.DirectConversation("u-leo"), leo, "assistant"},
		{chat.DirectConversation("u-stranger"), nil, "assistant"},
		{chat.Conversation{ID: "weird"}, arnar, ""},
	}
	for _, c := range cases {
		got := ""
		if p := r.Route(c.conv, c.person); p != nil {
			got = p.Name
		}
		if got != c.want {
			t.Errorf("Route(%s, %v) = %q, want %q", c.conv.ID, c.person, got, c.want)
		}
	}
	p := r.Route(chat.DirectConversation("x"), arnar)
	if p.Model != "default" || p.Reply != config.ReplyAddressed || len(p.Tools.Tools()) != 2 {
		t.Errorf("arnar profile = %+v", p)
	}
	if ms := r.UsingModule("meals"); len(ms) != 2 || ms[0].Name != "meals" {
		t.Errorf("using meals = %v", ms)
	}
}
