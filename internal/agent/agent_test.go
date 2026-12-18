package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/arnarg/bodi/internal/llm"
	"github.com/arnarg/bodi/internal/llm/fake"
)

func registry(t *testing.T, ran *[]string) *Registry {
	t.Helper()
	r := NewRegistry()
	mk := func(name string, mutates bool, run func(json.RawMessage) (string, error)) Tool {
		return Tool{Name: name, Description: name, Mutates: mutates, Run: func(_ context.Context, env Env, args json.RawMessage) (string, error) {
			*ran = append(*ran, name+":"+env.Person.Name)
			return run(args)
		}}
	}
	ok := func(json.RawMessage) (string, error) { return "ok", nil }
	for _, tl := range []Tool{
		mk("meals.search", false, func(a json.RawMessage) (string, error) {
			args, err := Args[struct{ Query string }](a)
			return "found " + args.Query, err
		}),
		mk("meals.commit", true, ok),
		mk("notes.remember", true, ok),
		mk("people.list", false, func(json.RawMessage) (string, error) { panic("boom") }),
	} {
		if err := r.Add(tl); err != nil {
			t.Fatal(err)
		}
	}
	return r
}

func TestSelect(t *testing.T) {
	r := registry(t, new([]string))
	ts, err := r.Select([]string{"meals.*", "people.list", "meals.search"})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(ts.Names(), ","); got != "meals.search,meals.commit,people.list" {
		t.Fatalf("names = %s", got)
	}
	if got := strings.Join(ts.Modules(), ","); got != "meals,people" {
		t.Fatalf("modules = %s", got)
	}
	if _, err := r.Select([]string{"meal.*"}); err == nil || !strings.Contains(err.Error(), "matches no tool") {
		t.Fatalf("typo not caught: %v", err)
	}
	all, _ := r.Select([]string{"*"})
	if len(all.Tools()) != 4 {
		t.Fatalf("* = %v", all.Names())
	}
	for _, bad := range []string{"Meals.search", "search", "meals.search.x", "meals-x.y"} {
		if err := NewRegistry().Add(Tool{Name: bad, Run: func(context.Context, Env, json.RawMessage) (string, error) { return "", nil }}); err == nil {
			t.Errorf("bad name %q accepted", bad)
		}
	}
}

func TestRunEnforcesAllowlist(t *testing.T) {
	var ran []string
	r := registry(t, &ran)
	ts, _ := r.Select([]string{"meals.search", "people.*"})
	m := &fake.Model{Responses: []*llm.Response{
		{ToolCalls: []llm.ToolCall{
			{ID: "1", Name: "meals__search", Arguments: `{"query":"dal"}`},
			{ID: "2", Name: "meals__commit", Arguments: `{}`},      // exists, but not allowed here
			{ID: "3", Name: "notes__remember", Arguments: `{}`},    // ditto
			{ID: "4", Name: "people__list", Arguments: `{}`},       // panics
			{ID: "5", Name: "meals__search", Arguments: `{"x":1}`}, // unknown field
		}},
		{Content: "Dal it is."},
	}}
	run := &Runner{Model: m}
	res, err := run.Run(context.Background(), Request{
		Model: "m", System: "sys", Tools: ts, MaxSteps: 4,
		History: []llm.Message{{Role: llm.RoleUser, Content: "Arnar: dinner?"}},
		Env:     Env{Profile: "meals"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Reply != "Dal it is." || res.Steps != 2 || res.ToolCalls != 5 {
		t.Fatalf("res = %+v", res)
	}
	if strings.Join(ran, ",") != "meals.search:,people.list:,meals.search:" {
		t.Fatalf("executed = %v (meals.commit and notes.remember must never run)", ran)
	}
	var offered []string
	for _, s := range m.Calls[0].Tools {
		offered = append(offered, s.Name)
	}
	if strings.Join(offered, ",") != "meals__search,people__list" {
		t.Fatalf("offered = %v", offered)
	}
	results := map[string]string{}
	for _, msg := range res.Transcript {
		if msg.Role == llm.RoleTool {
			results[msg.ToolCallID] = msg.Content
		}
	}
	if results["1"] != "found dal" || !strings.Contains(results["2"], `no tool named "meals__commit"`) ||
		!strings.Contains(results["3"], "no tool named") || results["4"] != "error: internal error in people.list" ||
		!strings.Contains(results["5"], "unknown field") {
		t.Fatalf("tool results = %v", results)
	}
}

func TestRunLastStepHasNoTools(t *testing.T) {
	loop := &llm.Response{ToolCalls: []llm.ToolCall{{ID: "x", Name: "meals__search", Arguments: `{"query":"a"}`}}}
	m := &fake.Model{Responses: []*llm.Response{loop, loop, {Content: "done"}}}
	r := registry(t, new([]string))
	ts, _ := r.Select([]string{"meals.search"})
	res, err := (&Runner{Model: m}).Run(context.Background(), Request{Tools: ts, MaxSteps: 3})
	if err != nil || res.Reply != "done" || res.Steps != 3 {
		t.Fatalf("res = %+v, %v", res, err)
	}
	if len(m.Calls[2].Tools) != 0 {
		t.Fatal("final step offered tools")
	}
	if last := m.Calls[2].Messages; last[len(last)-1].Content != "Tool budget used up. Answer now with what you have." {
		t.Fatalf("no budget notice: %+v", last[len(last)-1])
	}
}

func TestRunCarriesReasoning(t *testing.T) {
	thought := &llm.Reasoning{API: llm.APIResponses, Text: "search first", Details: []json.RawMessage{json.RawMessage(`{"type":"reasoning","id":"r1"}`)}}
	m := &fake.Model{Responses: []*llm.Response{
		{Reasoning: thought, ToolCalls: []llm.ToolCall{{ID: "x", Name: "meals__search", Arguments: `{"query":"a"}`}}},
		{Content: "done"},
	}}
	ts, _ := registry(t, new([]string)).Select([]string{"meals.search"})
	res, err := (&Runner{Model: m}).Run(context.Background(), Request{Tools: ts, MaxSteps: 3})
	if err != nil {
		t.Fatal(err)
	}
	if sent := m.Calls[1].Messages[1]; sent.Role != llm.RoleAssistant || sent.Reasoning != thought {
		t.Errorf("second call got %+v", sent)
	}
	if res.Transcript[0].Reasoning != thought {
		t.Errorf("transcript lost the reasoning: %+v", res.Transcript[0])
	}
}

func TestRunWithoutModel(t *testing.T) {
	if _, err := (&Runner{}).Run(context.Background(), Request{}); err != ErrNoModel {
		t.Fatalf("err = %v", err)
	}
}

func TestTruncateKeepsUTF8(t *testing.T) {
	s := truncate(strings.Repeat("ð", 10), 5)
	if !strings.HasPrefix(s, "ðð") || strings.ContainsRune(s, '�') {
		t.Fatalf("truncate = %q", s)
	}
}
