// Package console is a terminal chat transport for developing without a
// Signal number. Every line is a message from the current speaker in the
// current conversation: one of the configured groups, or a direct chat
// with the bot.
//
//	/as <name>          speak as another household member
//	/group [<id>]       list groups, or switch to one (also leaves a direct chat)
//	/dm                 toggle between the current group and a direct chat
//	/reply <n> <text>   quote-reply to message #n
//	/react <n> <emoji>  react to message #n
//	/attach <path> [caption]  send a file (images and voice messages reach the model)
//	/help               show this help
package console

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/arnarg/bodi/internal/chat"
)

// Transport is the console transport.
type Transport struct {
	in      io.Reader
	out     io.Writer
	botName string
	groups  []string // group ids (without the "group:" prefix)

	mu      sync.Mutex
	speaker string
	group   string
	direct  bool
	refs    []chat.MessageRef // index n-1 → message #n
	texts   []string
	clock   int64
}

// Options configures the console.
type Options struct {
	In      io.Reader
	Out     io.Writer
	Speaker string   // initial speaker name
	BotName string   // how the bot is shown and @-mentioned
	Groups  []string // selectable group ids; the first is current at start
}

// New returns a console transport.
func New(o Options) *Transport {
	if o.Speaker == "" {
		o.Speaker = "me"
	}
	if o.BotName == "" {
		o.BotName = "bodi"
	}
	if len(o.Groups) == 0 {
		o.Groups = []string{"console"}
	}
	return &Transport{in: o.In, out: o.Out, botName: o.BotName, groups: o.Groups, speaker: o.Speaker, group: o.Groups[0]}
}

func (t *Transport) Name() string { return "console" }
func (t *Transport) Self() chat.Sender {
	return chat.Sender{ID: t.botName, Name: t.botName, NameIsIdentity: true}
}

// nextRef allocates a message number and a strictly increasing timestamp.
func (t *Transport) nextRef(author, text string) (int, chat.MessageRef) {
	ts := time.Now().UnixMilli()
	if ts <= t.clock {
		ts = t.clock + 1
	}
	t.clock = ts
	ref := chat.MessageRef{AuthorID: author, Timestamp: ts}
	t.refs = append(t.refs, ref)
	t.texts = append(t.texts, text)
	return len(t.refs), ref
}

func (t *Transport) conv() chat.Conversation {
	if t.direct {
		return chat.DirectConversation(t.speaker)
	}
	c := chat.GroupConversation(t.group)
	c.Title = t.group
	return c
}

func (t *Transport) where() string {
	if t.direct {
		return "a direct chat with " + t.botName
	}
	return "group " + t.group
}

func (t *Transport) printf(format string, args ...any) {
	fmt.Fprintf(t.out, format, args...)
}

// Receive reads lines until EOF or ctx ends.
func (t *Transport) Receive(ctx context.Context, h chat.Handler) error {
	t.printf("Console chat. You are %s in %s. /help for commands.\n", t.speaker, t.where())
	lines := make(chan string)
	errc := make(chan error, 1)
	go func() {
		sc := bufio.NewScanner(t.in)
		for sc.Scan() {
			lines <- sc.Text()
		}
		errc <- sc.Err()
		close(lines)
	}()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case line, ok := <-lines:
			if !ok {
				return <-errc
			}
			msg, deliver := t.parse(strings.TrimSpace(line))
			if !deliver {
				continue
			}
			if err := h(ctx, msg); err != nil {
				slog.Error("console: handler failed", "err", err)
				t.printf("! handler error: %v\n", err)
			}
		}
	}
}

// parse turns a line into a message, or handles a local command.
func (t *Transport) parse(line string) (chat.Message, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if line == "" {
		return chat.Message{}, false
	}
	cmd, rest, _ := strings.Cut(line, " ")
	rest = strings.TrimSpace(rest)
	switch cmd {
	case "/help":
		t.printf("/as <name> · /group [<id>] · /dm · /reply <n> <text> · /react <n> <emoji> · /attach <path> [caption]\n")
		return chat.Message{}, false
	case "/as":
		if rest != "" {
			t.speaker = rest
			t.printf("(now speaking as %s in %s)\n", t.speaker, t.where())
		}
		return chat.Message{}, false
	case "/group":
		switch {
		case rest == "":
			t.printf("groups: %s\n", strings.Join(t.groups, ", "))
		case slices.Contains(t.groups, rest):
			t.group, t.direct = rest, false
			t.printf("(now in %s)\n", t.where())
		default:
			t.printf("unknown group %q; groups: %s\n", rest, strings.Join(t.groups, ", "))
		}
		return chat.Message{}, false
	case "/dm":
		t.direct = !t.direct
		t.printf("(now in %s)\n", t.where())
		return chat.Message{}, false
	}

	sender := chat.Sender{ID: t.speaker, Name: t.speaker, NameIsIdentity: true}
	msg := chat.Message{Conversation: t.conv(), Sender: sender, SentAt: time.Now(), Addressed: t.direct}
	switch cmd {
	case "/react", "/reply":
		nStr, arg, _ := strings.Cut(rest, " ")
		n, err := strconv.Atoi(nStr)
		if err != nil || n < 1 || n > len(t.refs) || strings.TrimSpace(arg) == "" {
			t.printf("usage: %s <message number> <%s>\n", cmd, map[string]string{"/react": "emoji", "/reply": "text"}[cmd])
			return chat.Message{}, false
		}
		target := t.refs[n-1]
		if cmd == "/react" {
			msg.Reaction = &chat.Reaction{Emoji: strings.TrimSpace(arg), Target: target}
		} else {
			msg.Text = arg
			msg.ReplyTo, msg.ReplyToText = &target, t.texts[n-1]
			msg.Addressed = msg.Addressed || target.AuthorID == t.botName
		}
	case "/attach":
		path, caption, _ := strings.Cut(rest, " ")
		abs, err := filepath.Abs(path)
		var fi os.FileInfo
		if err == nil {
			fi, err = os.Stat(abs)
		}
		if path == "" || err != nil || !fi.Mode().IsRegular() {
			t.printf("usage: /attach <path to a file> [caption]\n")
			return chat.Message{}, false
		}
		msg.Text = strings.TrimSpace(caption)
		msg.Attachments = []chat.Attachment{{
			ID: abs, ContentType: contentType(abs), Filename: filepath.Base(abs), Size: fi.Size(),
		}}
	default:
		msg.Text = line
	}
	if strings.Contains(strings.ToLower(msg.Text), "@"+strings.ToLower(t.botName)) {
		msg.Addressed = true
	}
	n, ref := t.nextRef(t.speaker, msg.Text)
	msg.Ref = ref
	t.printf("  (#%d)\n", n)
	return msg, true
}

func (t *Transport) Send(_ context.Context, m chat.Outgoing) (chat.MessageRef, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	n, ref := t.nextRef(t.botName, m.Text)
	where := ""
	if peer, ok := m.Conversation.Peer(); ok {
		where = " → " + peer
	} else if g, ok := m.Conversation.GroupID(); ok && (t.direct || g != t.group) {
		where = " [" + g + "]"
	}
	quote := ""
	if m.ReplyTo != nil {
		for i, r := range t.refs {
			if r == *m.ReplyTo {
				quote = fmt.Sprintf(" ↪#%d", i+1)
			}
		}
	}
	t.printf("#%d %s%s%s: %s\n", n, t.botName, where, quote, strings.ReplaceAll(m.Text, "\n", "\n    "))
	return ref, nil
}

func (t *Transport) React(_ context.Context, _ chat.Conversation, target chat.MessageRef, emoji string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	for i, r := range t.refs {
		if r == target {
			t.printf("  %s reacted %s to #%d\n", t.botName, emoji, i+1)
			return nil
		}
	}
	t.printf("  %s reacted %s\n", t.botName, emoji)
	return nil
}

func (t *Transport) Typing(context.Context, chat.Conversation, bool) error { return nil }

// audioTypes cover voice message files; Go's built-in MIME table has none
// and /etc/mime.types may be missing.
var audioTypes = map[string]string{
	".aac": "audio/aac", ".m4a": "audio/mp4", ".mp3": "audio/mpeg", ".ogg": "audio/ogg",
	".opus": "audio/ogg", ".wav": "audio/wav", ".flac": "audio/flac",
}

func contentType(path string) string {
	ext := strings.ToLower(filepath.Ext(path))
	if ct, ok := audioTypes[ext]; ok {
		return ct
	}
	return mime.TypeByExtension(ext)
}

// GetAttachment reads an /attach'ed file; its id is the file's path.
func (t *Transport) GetAttachment(_ context.Context, _ chat.Conversation, id string) ([]byte, error) {
	if !filepath.IsAbs(id) {
		return nil, fmt.Errorf("console: attachment %q: not a path", id)
	}
	return os.ReadFile(id)
}
