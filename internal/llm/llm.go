// Package llm is the adapter to any OpenAI-compatible API (OpenRouter by
// default), over Chat Completions or the Responses API, ported from
// meallm's System Two adapter. Run code depends on the Model interface so
// it stays testable without network access (see llm/fake).
package llm

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/shared"
)

// Role constants for Message.
const (
	RoleSystem    = "system"
	RoleUser      = "user"
	RoleAssistant = "assistant"
	RoleTool      = "tool"
)

// ToolCall is one requested tool invocation.
type ToolCall struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"` // raw JSON object
}

// Message is one conversation turn, tool results included.
type Message struct {
	Role       string     `json:"role"`
	Content    string     `json:"content"`
	ToolCallID string     `json:"tool_call_id,omitempty"` // RoleTool
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`   // RoleAssistant
	// Reasoning is what a reasoning model thought before this RoleAssistant
	// turn; sent back on later calls so the model carries on from it.
	Reasoning *Reasoning `json:"reasoning,omitempty"`
	// Images go with a RoleUser message's text (needs a vision model).
	// Never serialized: transcripts stored in the database stay small.
	Images []Image `json:"-"`
}

// Reasoning is a reasoning model's thinking for one assistant turn, kept
// as the provider returned it: often encrypted, and only meaningful to the
// same API (and model) that produced it.
type Reasoning struct {
	API API `json:"api"` // the format of Details
	// Text is the readable reasoning or its summary, when the provider
	// returns one. Only for logs and transcripts; never sent back.
	Text string `json:"text,omitempty"`
	// Details are sent back verbatim: the Responses API's reasoning items
	// (with encrypted_content), or OpenRouter's reasoning_details on Chat
	// Completions.
	Details []json.RawMessage `json:"details,omitempty"`
}

// Image is an inline image.
type Image struct {
	MIMEType string // image/jpeg, image/png, image/webp or image/gif
	Data     []byte
}

// Audio is an audio clip to transcribe.
type Audio struct {
	Format string // input_audio format: aac, m4a, mp3, ogg, wav, flac, aiff
	Data   []byte
}

// ToolSchema describes one tool.
type ToolSchema struct {
	Name        string
	Description string
	Parameters  json.RawMessage
}

// Usage is token accounting for one call.
type Usage struct {
	TokensIn  int
	TokensOut int
}

// Response is one non-streaming completion.
type Response struct {
	Content   string
	ToolCalls []ToolCall
	Reasoning *Reasoning // nil when the model returned none
	Usage     Usage
}

// Model is the surface run code uses. The model id is chosen per call
// because mealer uses different models per run kind.
type Model interface {
	Complete(ctx context.Context, model string, msgs []Message, tools []ToolSchema) (*Response, error)
	// CompleteJSON requests a strict-JSON-schema answer. Callers still
	// parse and validate the output; malformed output is their error.
	CompleteJSON(ctx context.Context, model string, msgs []Message, schemaName string, schema json.RawMessage) (string, Usage, error)
}

// ErrEmptyResponse is returned when the backend returns no choices.
var ErrEmptyResponse = errors.New("llm: empty response")

// API is the endpoint Complete and CompleteJSON call.
type API string

const (
	APIChatCompletions API = "chat_completions" // POST /chat/completions
	APIResponses       API = "responses"        // POST /responses
)

// OpenAI implements Model with the official SDK and a configurable base URL.
type OpenAI struct {
	client    openai.Client
	api       API
	multipart bool // Transcribe uploads multipart instead of base64 JSON
}

// NewOpenAI returns a client for baseURL (e.g. https://openrouter.ai/api/v1)
// that completes over api; empty means Chat Completions.
func NewOpenAI(baseURL, apiKey string, api API) *OpenAI {
	opts := []option.RequestOption{option.WithAPIKey(apiKey)}
	if baseURL != "" {
		opts = append(opts, option.WithBaseURL(baseURL))
	}
	return &OpenAI{client: openai.NewClient(opts...), api: api}
}

func (m *OpenAI) Complete(ctx context.Context, model string, msgs []Message, tools []ToolSchema) (*Response, error) {
	if m.api == APIResponses {
		return m.completeResponses(ctx, model, msgs, tools)
	}
	return m.completeChat(ctx, model, msgs, tools)
}

func (m *OpenAI) CompleteJSON(ctx context.Context, model string, msgs []Message, schemaName string, schema json.RawMessage) (string, Usage, error) {
	var params shared.FunctionParameters
	if err := json.Unmarshal(schema, &params); err != nil {
		return "", Usage{}, err
	}
	if m.api == APIResponses {
		return m.completeJSONResponses(ctx, model, msgs, schemaName, params)
	}
	return m.completeJSONChat(ctx, model, msgs, schemaName, params)
}

func (m *OpenAI) completeChat(ctx context.Context, model string, msgs []Message, tools []ToolSchema) (*Response, error) {
	params := openai.ChatCompletionNewParams{
		Model:    shared.ChatModel(model),
		Messages: toOpenAIMessages(msgs),
	}
	if len(tools) > 0 {
		params.Tools = toOpenAITools(tools)
	}
	resp, err := m.client.Chat.Completions.New(ctx, params)
	if err != nil {
		return nil, apiError(err)
	}
	out := &Response{Usage: usage(resp)}
	if len(resp.Choices) == 0 {
		return nil, ErrEmptyResponse
	}
	choice := resp.Choices[0]
	out.Content = choice.Message.Content
	out.Reasoning = chatReasoning(choice.Message)
	for _, tc := range choice.Message.ToolCalls {
		out.ToolCalls = append(out.ToolCalls, ToolCall{ID: tc.ID, Name: tc.Function.Name, Arguments: tc.Function.Arguments})
	}
	return out, nil
}

func (m *OpenAI) completeJSONChat(ctx context.Context, model string, msgs []Message, schemaName string, params shared.FunctionParameters) (string, Usage, error) {
	resp, err := m.client.Chat.Completions.New(ctx, openai.ChatCompletionNewParams{
		Model:    shared.ChatModel(model),
		Messages: toOpenAIMessages(msgs),
		ResponseFormat: openai.ChatCompletionNewParamsResponseFormatUnion{
			OfJSONSchema: &shared.ResponseFormatJSONSchemaParam{
				JSONSchema: shared.ResponseFormatJSONSchemaJSONSchemaParam{
					Name:   schemaName,
					Schema: params,
					Strict: openai.Bool(true),
				},
			},
		},
	})
	if err != nil {
		return "", Usage{}, apiError(err)
	}
	if len(resp.Choices) == 0 {
		return "", usage(resp), ErrEmptyResponse
	}
	return resp.Choices[0].Message.Content, usage(resp), nil
}

func usage(resp *openai.ChatCompletion) Usage {
	return Usage{TokensIn: int(resp.Usage.PromptTokens), TokensOut: int(resp.Usage.CompletionTokens)}
}

// chatReasoning reads the reasoning fields OpenRouter adds to a Chat
// Completions message: reasoning (text) and reasoning_details (what has to
// go back for the model to continue its reasoning).
func chatReasoning(msg openai.ChatCompletionMessage) *Reasoning {
	r := &Reasoning{API: APIChatCompletions}
	if f, ok := msg.JSON.ExtraFields["reasoning"]; ok {
		_ = json.Unmarshal([]byte(f.Raw()), &r.Text)
	}
	if f, ok := msg.JSON.ExtraFields["reasoning_details"]; ok {
		_ = json.Unmarshal([]byte(f.Raw()), &r.Details)
	}
	if r.Text == "" && len(r.Details) == 0 {
		return nil
	}
	return r
}

func toOpenAIMessages(msgs []Message) []openai.ChatCompletionMessageParamUnion {
	out := make([]openai.ChatCompletionMessageParamUnion, 0, len(msgs))
	for _, m := range msgs {
		switch m.Role {
		case RoleSystem:
			out = append(out, openai.SystemMessage(m.Content))
		case RoleUser:
			if len(m.Images) == 0 {
				out = append(out, openai.UserMessage(m.Content))
				continue
			}
			parts := []openai.ChatCompletionContentPartUnionParam{openai.TextContentPart(m.Content)}
			for _, img := range m.Images {
				parts = append(parts, openai.ImageContentPart(openai.ChatCompletionContentPartImageImageURLParam{
					URL: "data:" + img.MIMEType + ";base64," + base64.StdEncoding.EncodeToString(img.Data),
				}))
			}
			out = append(out, openai.UserMessage(parts))
		case RoleTool:
			out = append(out, openai.ToolMessage(m.Content, m.ToolCallID))
		case RoleAssistant:
			a := openai.ChatCompletionAssistantMessageParam{}
			a.Content.OfString = openai.String(m.Content)
			for _, tc := range m.ToolCalls {
				a.ToolCalls = append(a.ToolCalls, openai.ChatCompletionMessageToolCallUnionParam{
					OfFunction: &openai.ChatCompletionMessageFunctionToolCallParam{
						ID: tc.ID,
						Function: openai.ChatCompletionMessageFunctionToolCallFunctionParam{
							Name: tc.Name, Arguments: tc.Arguments,
						},
					},
				})
			}
			if r := m.Reasoning; r != nil && r.API == APIChatCompletions && len(r.Details) > 0 {
				a.SetExtraFields(map[string]any{"reasoning_details": r.Details})
			}
			out = append(out, openai.ChatCompletionMessageParamUnion{OfAssistant: &a})
		}
	}
	return out
}

func toOpenAITools(tools []ToolSchema) []openai.ChatCompletionToolUnionParam {
	out := make([]openai.ChatCompletionToolUnionParam, 0, len(tools))
	for _, t := range tools {
		var params shared.FunctionParameters
		_ = json.Unmarshal(t.Parameters, &params)
		out = append(out, openai.ChatCompletionToolUnionParam{
			OfFunction: &openai.ChatCompletionFunctionToolParam{
				Function: shared.FunctionDefinitionParam{
					Name: t.Name, Description: openai.String(t.Description), Parameters: params,
				},
			},
		})
	}
	return out
}

// apiError adds the provider's reason to an API error: the SDK's Error()
// only says "400 Bad Request", which leaves agent_runs and logs without the
// cause (an unknown model, an unsupported format, …).
func apiError(err error) error {
	var e *openai.Error
	if !errors.As(err, &e) {
		return err
	}
	msg := e.Message
	if msg == "" {
		msg = e.RawJSON()
	}
	if msg = strings.TrimSpace(msg); msg == "" {
		return err
	}
	if len(msg) > 500 {
		msg = msg[:500] + "…"
	}
	return fmt.Errorf("%w: %s", err, msg)
}
