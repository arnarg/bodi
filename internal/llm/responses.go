package llm

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/packages/param"
	"github.com/openai/openai-go/v3/responses"
	"github.com/openai/openai-go/v3/shared"
)

// The Responses API is used statelessly: every call carries the whole
// conversation (as with Chat Completions) and asks the provider not to
// store it, so nothing depends on previous_response_id. Reasoning comes
// back encrypted and goes back in with the turn it belongs to.

var reasoningInclude = []responses.ResponseIncludable{responses.ResponseIncludableReasoningEncryptedContent}

func (m *OpenAI) completeResponses(ctx context.Context, model string, msgs []Message, tools []ToolSchema) (*Response, error) {
	params := responses.ResponseNewParams{
		Model:   shared.ResponsesModel(model),
		Input:   responses.ResponseNewParamsInputUnion{OfInputItemList: toResponsesInput(msgs)},
		Store:   openai.Bool(false),
		Include: reasoningInclude,
	}
	if len(tools) > 0 {
		params.Tools = toResponsesTools(tools)
	}
	resp, err := m.client.Responses.New(ctx, params)
	if err != nil {
		return nil, apiError(err)
	}
	out := &Response{Content: resp.OutputText(), Usage: responsesUsage(resp), Reasoning: responsesReasoning(resp)}
	for _, item := range resp.Output {
		if item.Type == "function_call" {
			fc := item.AsFunctionCall()
			out.ToolCalls = append(out.ToolCalls, ToolCall{ID: fc.CallID, Name: fc.Name, Arguments: fc.Arguments})
		}
	}
	if out.Content == "" && len(out.ToolCalls) == 0 {
		return nil, responsesEmpty(resp)
	}
	return out, nil
}

func (m *OpenAI) completeJSONResponses(ctx context.Context, model string, msgs []Message, schemaName string, schema shared.FunctionParameters) (string, Usage, error) {
	resp, err := m.client.Responses.New(ctx, responses.ResponseNewParams{
		Model: shared.ResponsesModel(model),
		Input: responses.ResponseNewParamsInputUnion{OfInputItemList: toResponsesInput(msgs)},
		Store: openai.Bool(false),
		Text: responses.ResponseTextConfigParam{
			Format: responses.ResponseFormatTextConfigUnionParam{
				OfJSONSchema: &responses.ResponseFormatTextJSONSchemaConfigParam{
					Name:   schemaName,
					Schema: schema,
					Strict: openai.Bool(true),
				},
			},
		},
	})
	if err != nil {
		return "", Usage{}, apiError(err)
	}
	text := resp.OutputText()
	if text == "" {
		return "", responsesUsage(resp), responsesEmpty(resp)
	}
	return text, responsesUsage(resp), nil
}

// responsesEmpty explains a response with neither text nor tool calls: an
// incomplete one says why (e.g. max_output_tokens spent on reasoning).
func responsesEmpty(resp *responses.Response) error {
	if resp.Status == responses.ResponseStatusIncomplete && resp.IncompleteDetails.Reason != "" {
		return fmt.Errorf("%w: incomplete: %s", ErrEmptyResponse, resp.IncompleteDetails.Reason)
	}
	return ErrEmptyResponse
}

// responsesReasoning keeps a response's reasoning items as returned, with
// their summaries (or reasoning text) as Text.
func responsesReasoning(resp *responses.Response) *Reasoning {
	var r *Reasoning
	for _, item := range resp.Output {
		if item.Type != "reasoning" {
			continue
		}
		if r == nil {
			r = &Reasoning{API: APIResponses}
		}
		r.Details = append(r.Details, json.RawMessage(item.RawJSON()))
		ri := item.AsReasoning()
		var texts []string
		for _, s := range ri.Summary {
			texts = append(texts, s.Text)
		}
		if len(texts) == 0 {
			for _, c := range ri.Content {
				texts = append(texts, c.Text)
			}
		}
		if t := strings.TrimSpace(strings.Join(texts, "\n\n")); t != "" {
			if r.Text != "" {
				r.Text += "\n\n"
			}
			r.Text += t
		}
	}
	return r
}

func responsesUsage(resp *responses.Response) Usage {
	return Usage{TokensIn: int(resp.Usage.InputTokens), TokensOut: int(resp.Usage.OutputTokens)}
}

func toResponsesInput(msgs []Message) responses.ResponseInputParam {
	out := make(responses.ResponseInputParam, 0, len(msgs))
	for _, m := range msgs {
		switch m.Role {
		case RoleSystem:
			out = append(out, responses.ResponseInputItemParamOfMessage(m.Content, responses.EasyInputMessageRoleSystem))
		case RoleUser:
			if len(m.Images) == 0 {
				out = append(out, responses.ResponseInputItemParamOfMessage(m.Content, responses.EasyInputMessageRoleUser))
				continue
			}
			parts := responses.ResponseInputMessageContentListParam{responses.ResponseInputContentParamOfInputText(m.Content)}
			for _, img := range m.Images {
				parts = append(parts, responses.ResponseInputContentUnionParam{OfInputImage: &responses.ResponseInputImageParam{
					Detail:   responses.ResponseInputImageDetailAuto,
					ImageURL: openai.String("data:" + img.MIMEType + ";base64," + base64.StdEncoding.EncodeToString(img.Data)),
				}})
			}
			out = append(out, responses.ResponseInputItemParamOfMessage(parts, responses.EasyInputMessageRoleUser))
		case RoleTool:
			item := responses.ResponseInputItemParamOfFunctionCallOutput(m.Content)
			item.OfFunctionCallOutput.CallID = openai.String(m.ToolCallID)
			out = append(out, item)
		case RoleAssistant:
			// Reasoning, text and tool calls are separate items here, in
			// the order the model produced them.
			if r := m.Reasoning; r != nil && r.API == APIResponses {
				for _, d := range r.Details {
					item := param.Override[responses.ResponseReasoningItemParam](d)
					out = append(out, responses.ResponseInputItemUnionParam{OfReasoning: &item})
				}
			}
			if m.Content != "" {
				out = append(out, responses.ResponseInputItemParamOfMessage(m.Content, responses.EasyInputMessageRoleAssistant))
			}
			for _, tc := range m.ToolCalls {
				out = append(out, responses.ResponseInputItemParamOfFunctionCall(tc.Arguments, tc.ID, tc.Name))
			}
		}
	}
	return out
}

func toResponsesTools(tools []ToolSchema) []responses.ToolUnionParam {
	out := make([]responses.ToolUnionParam, 0, len(tools))
	for _, t := range tools {
		var params shared.FunctionParameters
		_ = json.Unmarshal(t.Parameters, &params)
		// The Responses API makes function tools strict unless told
		// otherwise; the module schemas aren't written for strict mode.
		out = append(out, responses.ToolUnionParam{OfFunction: &responses.FunctionToolParam{
			Name: t.Name, Description: openai.String(t.Description), Parameters: params, Strict: openai.Bool(false),
		}})
	}
	return out
}
