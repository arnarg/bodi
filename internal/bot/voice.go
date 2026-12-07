package bot

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/arnarg/bodi/internal/chat"
	"github.com/arnarg/bodi/internal/llm"
	"github.com/arnarg/bodi/internal/profile"
	"github.com/arnarg/bodi/internal/store"
)

// maxVoiceBytes caps a voice message sent for transcription (signal-cli
// returns it base64-encoded in one JSON-RPC line). Voice notes are about
// 1 MB for several minutes.
const maxVoiceBytes = 8 << 20

// noSpeech stands in for an empty transcript (a clip without words).
const noSpeech = "(no speech)"

func (b *Bot) canTranscribe() bool {
	return b.TranscribeModel != "" && b.Transcriber != nil
}

// voiceMessage returns the bracketed note for attachment j of m (a voice
// message) and its transcript, transcribing it on first sight and keeping
// the transcript in the log. A failed transcription is retried next run.
func (b *Bot) voiceMessage(ctx context.Context, p *profile.Profile, conv chat.Conversation, m store.LoggedMessage, j int) (note, text string) {
	a := &m.Attachments[j]
	if a.Transcript != "" {
		return "voice message", a.Transcript
	}
	if !b.canTranscribe() {
		return "sent a voice message (you can't listen to it)", ""
	}
	if a.Size > maxVoiceBytes {
		return "sent a voice message (too long to transcribe)", ""
	}
	t, err := b.transcribe(ctx, p, conv, m, *a)
	if errors.Is(err, errTooLarge) {
		return "sent a voice message (too long to transcribe)", ""
	}
	if err != nil {
		b.log().Warn("transcribe voice message", "conversation", conv.ID, "id", a.ID, "err", err)
		return "sent a voice message (couldn't transcribe it)", ""
	}
	a.Transcript = t
	if err := b.Store.SetAttachments(context.WithoutCancel(ctx), m.ID, m.Attachments); err != nil {
		b.log().Error("keep transcript", "conversation", conv.ID, "id", a.ID, "err", err)
	}
	return "voice message", t
}

var errTooLarge = errors.New("voice message too large")

// transcribe fetches a voice message and has the transcription model write
// it down (the /audio/transcriptions endpoint). The call is recorded as an agent run of kind "transcribe".
func (b *Bot) transcribe(ctx context.Context, p *profile.Profile, conv chat.Conversation, m store.LoggedMessage, a chat.Attachment) (string, error) {
	data, err := b.Transport.GetAttachment(ctx, conv, a.ID)
	if err != nil {
		return "", fmt.Errorf("fetch: %w", err)
	}
	if len(data) > maxVoiceBytes {
		return "", errTooLarge
	}
	start := time.Now()
	res, err := b.Transcriber.Transcribe(ctx, b.TranscribeModel, llm.Audio{Format: a.AudioFormat(), Data: data})
	var text string
	var usage llm.Usage
	summary := fmt.Sprintf("voice message, %s, %d KB", a.AudioFormat(), len(data)>>10)
	if err == nil {
		usage = res.Usage
		if res.Seconds > 0 {
			summary += fmt.Sprintf(", %.0f s", res.Seconds)
		}
		text = strings.TrimSpace(res.Text)
		if text == "" {
			text = noSpeech
		}
	}
	if _, rerr := b.Store.RecordAgentRun(context.WithoutCancel(ctx), store.AgentRun{
		Kind: "transcribe", Profile: p.Name, ConversationID: conv.ID, Trigger: fmt.Sprintf("%s@%d", m.AuthorID, m.SentTS),
		Model: b.TranscribeModel, InputSummary: summary,
		Transcript: text, TokensIn: usage.TokensIn, TokensOut: usage.TokensOut, Duration: time.Since(start), Err: err,
	}); rerr != nil {
		b.log().Error("record agent run", "err", rerr)
	}
	return text, err
}
