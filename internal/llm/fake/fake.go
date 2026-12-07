// Package fake is a scripted llm.Model for tests.
package fake

import (
	"context"
	"encoding/json"
	"errors"
	"sync"

	"github.com/arnarg/bodi/internal/llm"
)

// JSONFunc answers one CompleteJSON call.
type JSONFunc func(model string, msgs []llm.Message, schemaName string) (string, error)

// Model is a scripted llm.Model and llm.Transcriber.
type Model struct {
	mu sync.Mutex
	// JSON answers CompleteJSON; nil returns an error.
	JSON JSONFunc
	// Responses are returned by Complete in order.
	Responses []*llm.Response
	// Func answers Complete once Responses is exhausted.
	Func func(model string, msgs []llm.Message, tools []llm.ToolSchema) (*llm.Response, error)
	// TranscribeFunc answers Transcribe; nil returns an error.
	TranscribeFunc func(model string, audio llm.Audio) (*llm.Transcription, error)
	// Calls records every request.
	Calls []Call
}

// Call is one recorded request.
type Call struct {
	Model      string
	Messages   []llm.Message
	Tools      []llm.ToolSchema
	SchemaName string
}

// Complete returns the next scripted response, or calls Func when the
// script is empty and Func is set.
func (m *Model) Complete(_ context.Context, model string, msgs []llm.Message, tools []llm.ToolSchema) (*llm.Response, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Calls = append(m.Calls, Call{Model: model, Messages: append([]llm.Message(nil), msgs...), Tools: tools})
	if len(m.Responses) == 0 {
		if m.Func != nil {
			return m.Func(model, msgs, tools)
		}
		return nil, errors.New("fake: no scripted response")
	}
	r := m.Responses[0]
	m.Responses = m.Responses[1:]
	return r, nil
}

// LastCall returns the most recent request.
func (m *Model) LastCall() Call {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.Calls) == 0 {
		return Call{}
	}
	return m.Calls[len(m.Calls)-1]
}

func (m *Model) CompleteJSON(_ context.Context, model string, msgs []llm.Message, schemaName string, _ json.RawMessage) (string, llm.Usage, error) {
	m.mu.Lock()
	m.Calls = append(m.Calls, Call{Model: model, Messages: msgs, SchemaName: schemaName})
	f := m.JSON
	m.mu.Unlock()
	if f == nil {
		return "", llm.Usage{}, errors.New("fake: no JSON func")
	}
	out, err := f(model, msgs, schemaName)
	return out, llm.Usage{TokensIn: 10, TokensOut: 5}, err
}

func (m *Model) Transcribe(_ context.Context, model string, audio llm.Audio) (*llm.Transcription, error) {
	m.mu.Lock()
	f := m.TranscribeFunc
	m.mu.Unlock()
	if f == nil {
		return nil, errors.New("fake: no transcribe func")
	}
	return f(model, audio)
}
