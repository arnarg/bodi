package llm

import (
	"context"
	"encoding/base64"
)

// Transcriber turns speech into text with a transcription model
// (POST /audio/transcriptions, OpenRouter's JSON form).
type Transcriber interface {
	Transcribe(ctx context.Context, model string, audio Audio) (*Transcription, error)
}

// Transcription is what was said in a clip.
type Transcription struct {
	Text    string
	Seconds float64 // the clip's length, when the provider reports it
	Usage   Usage   // tokens, when the model is billed by them
}

type transcriptionRequest struct {
	Model      string          `json:"model"`
	InputAudio transcribeAudio `json:"input_audio"`
}

type transcribeAudio struct {
	Data   string `json:"data"` // base64, not a data: URL
	Format string `json:"format"`
}

type transcriptionResponse struct {
	Text  string `json:"text"`
	Usage struct {
		Seconds      float64 `json:"seconds"`
		InputTokens  int     `json:"input_tokens"`
		OutputTokens int     `json:"output_tokens"`
	} `json:"usage"`
}

// Transcribe sends the clip as base64 JSON. OpenAI's own endpoint only
// takes multipart uploads; OpenRouter takes both.
func (m *OpenAI) Transcribe(ctx context.Context, model string, audio Audio) (*Transcription, error) {
	req := transcriptionRequest{Model: model, InputAudio: transcribeAudio{
		Data: base64.StdEncoding.EncodeToString(audio.Data), Format: audio.Format,
	}}
	var res transcriptionResponse
	if err := m.client.Post(ctx, "audio/transcriptions", req, &res); err != nil {
		return nil, apiError(err)
	}
	return &Transcription{
		Text: res.Text, Seconds: res.Usage.Seconds,
		Usage: Usage{TokensIn: res.Usage.InputTokens, TokensOut: res.Usage.OutputTokens},
	}, nil
}
