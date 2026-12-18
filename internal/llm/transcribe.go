package llm

import (
	"bytes"
	"context"
	"encoding/base64"

	"github.com/openai/openai-go/v3"
)

// Transcriber turns speech into text with a transcription model
// (POST /audio/transcriptions).
type Transcriber interface {
	Transcribe(ctx context.Context, model string, audio Audio) (*Transcription, error)
}

// Transcription is what was said in a clip.
type Transcription struct {
	Text    string
	Seconds float64 // the clip's length, when the provider reports it
	Usage   Usage   // tokens, when the model is billed by them
}

// NewTranscriber returns a client for baseURL's /audio/transcriptions.
// multipart uploads the clip as a file (OpenAI, CrispASR, whisper.cpp,
// LocalAI, …); otherwise it's sent as base64 JSON (OpenRouter). An empty
// apiKey sends no Authorization header, for local servers.
func NewTranscriber(baseURL, apiKey string, multipart bool) *OpenAI {
	m := NewOpenAI(baseURL, apiKey, "")
	m.multipart = multipart
	return m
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

// Transcribe sends the clip as base64 JSON, OpenRouter's form, or as a
// multipart upload when the client was made with multipart.
func (m *OpenAI) Transcribe(ctx context.Context, model string, audio Audio) (*Transcription, error) {
	if m.multipart {
		return m.transcribeMultipart(ctx, model, audio)
	}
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

// transcribeMultipart uploads the clip as the form's file part, named
// voice.<format> since servers tell the format by the extension.
func (m *OpenAI) transcribeMultipart(ctx context.Context, model string, audio Audio) (*Transcription, error) {
	file := openai.File(bytes.NewReader(audio.Data), "voice."+audio.Format, audioMIMETypes[audio.Format])
	res, err := m.client.Audio.Transcriptions.New(ctx, openai.AudioTranscriptionNewParams{
		File: file, Model: openai.AudioModel(model),
		ResponseFormat: openai.AudioResponseFormatJSON,
	})
	if err != nil {
		return nil, apiError(err)
	}
	seconds := res.Usage.Seconds
	if seconds == 0 {
		seconds = res.Duration // servers that answer verbose_json
	}
	return &Transcription{
		Text: res.Text, Seconds: seconds,
		Usage: Usage{TokensIn: int(res.Usage.InputTokens), TokensOut: int(res.Usage.OutputTokens)},
	}, nil
}

// audioMIMETypes are the file parts' content types, by Audio.Format.
var audioMIMETypes = map[string]string{
	"aac": "audio/aac", "m4a": "audio/mp4", "mp3": "audio/mpeg", "ogg": "audio/ogg",
	"wav": "audio/wav", "flac": "audio/flac", "aiff": "audio/aiff",
}
