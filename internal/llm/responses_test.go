package llm

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func responsesServer(t *testing.T, check func(body map[string]any), reply string) *OpenAI {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/responses" {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		check(body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(reply))
	}))
	t.Cleanup(srv.Close)
	return NewOpenAI(srv.URL+"/v1", "key", APIResponses)
}

func TestResponsesCompleteRoundTripsToolCalls(t *testing.T) {
	m := responsesServer(t, func(body map[string]any) {
		if body["store"] != false || body["model"] != "gpt" {
			t.Errorf("store = %v, model = %v", body["store"], body["model"])
		}
		if b, _ := json.Marshal(body["include"]); string(b) != `["reasoning.encrypted_content"]` {
			t.Errorf("include = %s", b)
		}
		b, _ := json.Marshal(body["input"])
		got := string(b)
		for _, want := range []string{
			`{"content":"be brief","role":"system"}`,
			`{"text":"Arnar: what is this?","type":"input_text"}`,
			`{"detail":"auto","image_url":"data:image/png;base64,cG5n","type":"input_image"}`,
			`{"encrypted_content":"enc0","id":"rs0","summary":[],"type":"reasoning"},{"content":"Let me look.","role":"assistant"}`,
			`{"arguments":"{\"q\":\"x\"}","call_id":"c1","name":"meals__search","type":"function_call"}`,
			`{"call_id":"c1","output":"[]","type":"function_call_output"}`,
		} {
			if !strings.Contains(got, want) {
				t.Errorf("missing %s in %s", want, got)
			}
		}
		b, _ = json.Marshal(body["tools"])
		if want := `[{"description":"Search","name":"meals__search","parameters":{"type":"object"},"strict":false,"type":"function"}]`; string(b) != want {
			t.Errorf("tools = %s, want %s", b, want)
		}
	}, `{"id":"r1","object":"response","status":"completed","output":[
		{"type":"reasoning","id":"rs1","summary":[{"type":"summary_text","text":"Need the recipe."}],"encrypted_content":"enc1"},
		{"type":"message","id":"m1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"Checking.","annotations":[]}]},
		{"type":"function_call","id":"fc1","call_id":"c2","name":"meals__get","arguments":"{\"id\":1}","status":"completed"}
	],"usage":{"input_tokens":30,"output_tokens":7,"total_tokens":37}}`)

	resp, err := m.Complete(context.Background(), "gpt", []Message{
		{Role: RoleSystem, Content: "be brief"},
		{Role: RoleUser, Content: "Arnar: what is this?", Images: []Image{{MIMEType: "image/png", Data: []byte("png")}}},
		{Role: RoleAssistant, Content: "Let me look.", Reasoning: &Reasoning{API: APIResponses, Details: []json.RawMessage{
			json.RawMessage(`{"type":"reasoning","id":"rs0","summary":[],"encrypted_content":"enc0"}`),
		}}, ToolCalls: []ToolCall{{ID: "c1", Name: "meals__search", Arguments: `{"q":"x"}`}}},
		{Role: RoleTool, ToolCallID: "c1", Content: "[]"},
	}, []ToolSchema{{Name: "meals__search", Description: "Search", Parameters: json.RawMessage(`{"type":"object"}`)}})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Content != "Checking." || resp.Usage != (Usage{TokensIn: 30, TokensOut: 7}) {
		t.Errorf("response = %+v", resp)
	}
	if r := resp.Reasoning; r == nil || r.API != APIResponses || r.Text != "Need the recipe." || len(r.Details) != 1 ||
		!strings.Contains(string(r.Details[0]), `"encrypted_content":"enc1"`) {
		t.Errorf("reasoning = %+v", r)
	}
	if len(resp.ToolCalls) != 1 || resp.ToolCalls[0] != (ToolCall{ID: "c2", Name: "meals__get", Arguments: `{"id":1}`}) {
		t.Errorf("tool calls = %+v", resp.ToolCalls)
	}
}

func TestResponsesCompleteJSON(t *testing.T) {
	m := responsesServer(t, func(body map[string]any) {
		b, _ := json.Marshal(body["text"])
		if want := `{"format":{"name":"labels","schema":{"type":"object"},"strict":true,"type":"json_schema"}}`; string(b) != want {
			t.Errorf("text = %s, want %s", b, want)
		}
	}, `{"id":"r1","object":"response","status":"completed","output":[
		{"type":"message","id":"m1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"{\"ok\":true}","annotations":[]}]}
	],"usage":{"input_tokens":3,"output_tokens":2,"total_tokens":5}}`)

	out, usage, err := m.CompleteJSON(context.Background(), "gpt", []Message{{Role: RoleUser, Content: "hi"}}, "labels", json.RawMessage(`{"type":"object"}`))
	if err != nil || out != `{"ok":true}` || usage != (Usage{TokensIn: 3, TokensOut: 2}) {
		t.Errorf("CompleteJSON = %q, %+v, %v", out, usage, err)
	}
}

func TestResponsesIncompleteIsAnError(t *testing.T) {
	m := responsesServer(t, func(map[string]any) {}, `{"id":"r1","object":"response","status":"incomplete",
		"incomplete_details":{"reason":"max_output_tokens"},
		"output":[{"type":"reasoning","id":"rs1","summary":[]}],"usage":{"input_tokens":3,"output_tokens":9,"total_tokens":12}}`)

	_, err := m.Complete(context.Background(), "gpt", []Message{{Role: RoleUser, Content: "hi"}}, nil)
	if !errors.Is(err, ErrEmptyResponse) || !strings.Contains(err.Error(), "max_output_tokens") {
		t.Errorf("err = %v", err)
	}
}
