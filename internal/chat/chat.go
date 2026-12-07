// Package chat defines the transport-neutral conversation surface the bot
// talks to (docs/design.md §4). Implementations: chat/signalcli
// (production) and chat/console (development without a phone number).
package chat

import (
	"context"
	"strings"
	"time"
)

// Conversation identifies a chat. IDs are "group:<id>" for groups and
// "direct:<peer id>" for direct chats; profiles bind group IDs verbatim
// (docs/design.md §5).
type Conversation struct {
	ID     string
	Direct bool
	Title  string // group name when the transport knows it; display only
}

// GroupConversation returns the conversation for a group id.
func GroupConversation(id string) Conversation { return Conversation{ID: GroupPrefix + id} }

// DirectConversation returns the direct chat with a peer.
func DirectConversation(peer string) Conversation {
	return Conversation{ID: DirectPrefix + peer, Direct: true}
}

// Conversation ID prefixes.
const (
	GroupPrefix  = "group:"
	DirectPrefix = "direct:"
)

// GroupID returns the group id of a group conversation.
func (c Conversation) GroupID() (string, bool) { return strings.CutPrefix(c.ID, GroupPrefix) }

// Peer returns the peer id of a direct conversation.
func (c Conversation) Peer() (string, bool) { return strings.CutPrefix(c.ID, DirectPrefix) }

// Sender identifies who wrote a message.
type Sender struct {
	ID     string // stable transport identity (Signal ACI, console name)
	Number string // phone number when the transport knows it
	Name   string // display name, for humans and prompts only
	// NameIsIdentity marks transports where the name *is* the identity
	// (console): the person registry may then match members by name.
	NameIsIdentity bool
}

// MessageRef points at a message: Signal identifies messages by
// (author, sent timestamp).
type MessageRef struct {
	AuthorID  string
	Timestamp int64
}

// Reaction is an emoji reaction to an earlier message.
type Reaction struct {
	Emoji   string
	Target  MessageRef
	Removed bool
}

// BaseEmoji is an emoji without skin tones or presentation selectors
// (U+FE0F), so "❤️" and "❤", or "👍🏽" and "👍", compare equal.
func BaseEmoji(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\uFE0F' || r >= 0x1F3FB && r <= 0x1F3FF {
			return -1
		}
		return r
	}, strings.TrimSpace(s))
}

// ReadReceipt says the sender has read the bot's messages with these sent
// timestamps. Signal doesn't say in which conversation.
type ReadReceipt struct {
	Timestamps []int64
}

// Attachment is a file sent with a message (fetched lazily by id).
type Attachment struct {
	ID          string `json:"id"`
	ContentType string `json:"content_type"`
	Filename    string `json:"filename,omitempty"`
	Size        int64  `json:"size,omitempty"`
	// Transcript is what a voice message says, filled in by the bot the
	// first time the message is in a model's history and kept in the log.
	Transcript string `json:"transcript,omitempty"`
}

// audioFormats maps audio MIME types to the input_audio format names
// transcription APIs use. Signal voice notes are audio/aac.
var audioFormats = map[string]string{
	"audio/aac": "aac", "audio/x-aac": "aac",
	"audio/mp4": "m4a", "audio/m4a": "m4a", "audio/x-m4a": "m4a",
	"audio/mpeg": "mp3", "audio/mp3": "mp3",
	"audio/ogg": "ogg", "audio/opus": "ogg",
	"audio/wav": "wav", "audio/x-wav": "wav", "audio/wave": "wav",
	"audio/flac": "flac", "audio/x-flac": "flac",
	"audio/aiff": "aiff", "audio/x-aiff": "aiff",
}

// AudioFormat is the input_audio format of an audio attachment a model
// can listen to, or "" for anything else.
func (a Attachment) AudioFormat() string { return audioFormats[a.mediaType()] }

func (a Attachment) mediaType() string {
	ct, _, _ := strings.Cut(a.ContentType, ";")
	return strings.ToLower(strings.TrimSpace(ct))
}

// imageTypes are the image formats vision models accept.
var imageTypes = map[string]bool{"image/jpeg": true, "image/png": true, "image/webp": true, "image/gif": true}

// IsImage reports whether the attachment is an image a vision model can read.
func (a Attachment) IsImage() bool {
	return imageTypes[a.mediaType()]
}

// Message is one incoming message.
type Message struct {
	Conversation Conversation
	Sender       Sender
	Ref          MessageRef // this message's own ref (reply/react target)
	SentAt       time.Time
	Text         string
	ReplyTo      *MessageRef // quoted message, if any
	ReplyToText  string
	Reaction     *Reaction
	Attachments  []Attachment
	// Read is set (and nothing else but Sender and SentAt) for a read
	// receipt. Its Conversation is empty.
	Read *ReadReceipt
	// Addressed is true when the message is clearly meant for the bot: an
	// @-mention, a quote-reply to the bot, or a direct chat.
	Addressed bool
}

// Outgoing is a message the bot sends.
type Outgoing struct {
	Conversation Conversation
	Text         string
	ReplyTo      *MessageRef
}

// Handler processes one incoming message. Transports call it
// sequentially, in arrival order. A handler should persist the message and
// return promptly; long work (agent runs) belongs on another goroutine.
// Calling the transport's Send/React/Typing from a handler is allowed.
type Handler func(ctx context.Context, m Message) error

// Transport is a chat backend.
type Transport interface {
	// Name is a short transport id stored with logged messages ("signal").
	Name() string
	// Receive delivers incoming messages to h until ctx ends or the
	// transport fails permanently. Handler errors are logged, not fatal.
	Receive(ctx context.Context, h Handler) error
	// Send posts a message and returns its ref.
	Send(ctx context.Context, m Outgoing) (MessageRef, error)
	// React adds an emoji reaction to target.
	React(ctx context.Context, conv Conversation, target MessageRef, emoji string) error
	// GetAttachment returns the content of attachment id received in conv.
	GetAttachment(ctx context.Context, conv Conversation, id string) ([]byte, error)
	// Typing shows or clears the typing indicator.
	Typing(ctx context.Context, conv Conversation, on bool) error
	// Self is the bot's own identity in this transport.
	Self() Sender
}
