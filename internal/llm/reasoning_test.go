package llm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// OpenRouter puts reasoning and reasoning_details on a Chat Completions
// message; reasoning_details has to go back on the assistant turn.
func TestChatReasoningRoundTrips(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []json.RawMessage `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if len(body.Messages) != 3 || !strings.Contains(string(body.Messages[1]), `"reasoning_details":[{"type":"reasoning.encrypted","data":"old"}]`) {
			t.Errorf("messages = %s", body.Messages)
		}
		if strings.Contains(string(body.Messages[1]), `"reasoning":`) {
			t.Errorf("reasoning text sent back: %s", body.Messages[1])
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"c","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"finish_reason":"stop",
			"message":{"role":"assistant","content":"Pizza.","reasoning":"They asked for dinner.",
			"reasoning_details":[{"type":"reasoning.encrypted","data":"new"}]}}]}`))
	}))
	defer srv.Close()

	resp, err := NewOpenAI(srv.URL, "key", APIChatCompletions).Complete(context.Background(), "m", []Message{
		{Role: RoleUser, Content: "dinner?"},
		{Role: RoleAssistant, Content: "Thinking.", Reasoning: &Reasoning{API: APIChatCompletions, Text: "hmm",
			Details: []json.RawMessage{json.RawMessage(`{"type":"reasoning.encrypted","data":"old"}`)}}},
		{Role: RoleUser, Content: "well?"},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	r := resp.Reasoning
	if r == nil || r.API != APIChatCompletions || r.Text != "They asked for dinner." || len(r.Details) != 1 || string(r.Details[0]) != `{"type":"reasoning.encrypted","data":"new"}` {
		t.Errorf("reasoning = %+v", r)
	}
}

// Reasoning from one API is never sent to the other.
func TestReasoningStaysWithItsAPI(t *testing.T) {
	msgs := []Message{{Role: RoleAssistant, Content: "x", Reasoning: &Reasoning{API: APIResponses, Details: []json.RawMessage{json.RawMessage(`{"type":"reasoning","id":"r"}`)}}}}
	b, _ := json.Marshal(toOpenAIMessages(msgs))
	if strings.Contains(string(b), "reasoning") {
		t.Errorf("chat messages = %s", b)
	}
	msgs[0].Reasoning.API = APIChatCompletions
	b, _ = json.Marshal(toResponsesInput(msgs))
	if strings.Contains(string(b), "reasoning") {
		t.Errorf("responses input = %s", b)
	}
}
