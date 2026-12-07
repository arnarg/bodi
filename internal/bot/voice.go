package bot

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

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

func hasAudio(atts []chat.Attachment) bool {
	return slices.ContainsFunc(atts, func(a chat.Attachment) bool { return a.AudioFormat() != "" })
}

// transcribeNew transcribes the voice messages of a message as it arrives,
// so every voice message is in the log as text (for later runs and the
// memory module), not only those a run happens to see. A group voice
// message that calls the bot by name is marked addressed.
func (b *Bot) transcribeNew(ctx context.Context, p *profile.Profile, it *item) {
	if !b.canTranscribe() || !hasAudio(it.msg.Attachments) {
		return
	}
	m := store.LoggedMessage{
		ID: it.logID, AuthorID: firstNonEmpty(it.msg.Ref.AuthorID, it.msg.Sender.ID), SentTS: it.msg.Ref.Timestamp,
		Attachments: slices.Clone(it.msg.Attachments),
	}
	said := b.transcribeAll(ctx, p, it.msg.Conversation, &m)
	it.msg.Attachments = m.Attachments
	if !it.msg.Conversation.Direct && slices.ContainsFunc(said, b.callsBot) {
		it.msg.Addressed = true
	}
}

// transcribeAll transcribes a logged message's voice messages that aren't
// yet, keeping the transcripts on m and in the log, and returns what each
// says.
func (b *Bot) transcribeAll(ctx context.Context, p *profile.Profile, conv chat.Conversation, m *store.LoggedMessage) []string {
	var said []string
	for j, a := range m.Attachments {
		if a.AudioFormat() == "" {
			continue
		}
		if _, text := b.voiceMessage(ctx, p, conv, *m, j); text != "" {
			said = append(said, text)
		}
	}
	return said
}

// callWords is how early in a voice message the bot's name must come to
// address it: "Boði, …", "Hey Boði, …", "OK so Boði, …". Later, it's
// more likely talk about the bot than to it.
const callWords = 3

// callsBot reports whether a transcript calls the bot by its name or an
// alias in its first words. Transcription spells names loosely, so case
// and accents don't matter.
func (b *Bot) callsBot(text string) bool {
	words := strings.FieldsFunc(foldName(text), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) })
	words = words[:min(len(words), callWords)]
	for _, n := range append([]string{b.botName()}, b.Aliases...) {
		if slices.Contains(words, foldName(strings.TrimSpace(n))) {
			return true
		}
	}
	return false
}

var accents = strings.NewReplacer(
	"á", "a", "à", "a", "â", "a", "ä", "a", "ã", "a", "å", "a", "ā", "a",
	"é", "e", "è", "e", "ê", "e", "ë", "e", "ē", "e",
	"í", "i", "ì", "i", "î", "i", "ï", "i", "ī", "i",
	"ó", "o", "ò", "o", "ô", "o", "ö", "o", "õ", "o", "ø", "o", "ō", "o",
	"ú", "u", "ù", "u", "û", "u", "ü", "u", "ū", "u",
	"ý", "y", "ÿ", "y", "ç", "c", "ñ", "n",
	"ð", "d", "þ", "th", "æ", "ae", "œ", "oe", "ß", "ss",
)

// foldName lower-cases s and spells accented letters plainly, so "Bóði"
// and "BODI" both read "bodi".
func foldName(s string) string { return accents.Replace(strings.ToLower(s)) }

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
