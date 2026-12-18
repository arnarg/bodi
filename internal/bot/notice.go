package bot

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/arnarg/bodi/internal/chat"
	"github.com/arnarg/bodi/internal/domain"
	"github.com/arnarg/bodi/internal/llm"
	"github.com/arnarg/bodi/internal/module"
	"github.com/arnarg/bodi/internal/profile"
	"github.com/arnarg/bodi/internal/store"
)

const (
	// phraseTimeout bounds the model call that words a notice; after it
	// the plain text goes out, so a slow model never delays a reminder much.
	phraseTimeout = 10 * time.Second
	// phraseContext is how many recent messages of the chat the model sees,
	// so it writes in the chat's language and doesn't repeat itself.
	phraseContext = 6
	// phraseMaxRunes caps a phrased notice; anything longer is the model
	// rambling, and the plain text goes out instead.
	phraseMaxRunes = 400
	// phraseEarlier is how many of a notice's earlier notices the model
	// sees (the newest).
	phraseEarlier = 15
)

// noticeText is what Notify sends for n: phrased in the profile's voice
// when n asks for it and a model is available, else n.Text.
func (b *Bot) noticeText(ctx context.Context, p *profile.Profile, conv chat.Conversation, person domain.Person, moduleName string, n module.Notice) string {
	if n.Phrase == "" || b.Runner == nil || b.Runner.Model == nil {
		return n.Text
	}
	text, err := b.phrase(ctx, p, conv, person, moduleName, n)
	if err != nil {
		if ctx.Err() == nil {
			b.log().Warn("phrasing a notice failed; sending it plain", "module", moduleName, "conversation", conv.ID, "err", err)
		}
		return n.Text
	}
	return n.Prefix + text + n.Suffix
}

// phrase asks the model to word a notice in the profile's voice.
func (b *Bot) phrase(ctx context.Context, p *profile.Profile, conv chat.Conversation, person domain.Person, moduleName string, n module.Notice) (string, error) {
	model := firstNonEmpty(b.NoticeModel, p.Model)
	what := n.Phrase
	system := b.phraseSystem(ctx, p, conv, person, b.earlier(ctx, conv, person, moduleName, n.Earlier))
	msgs := []llm.Message{
		{Role: llm.RoleSystem, Content: system},
		{Role: llm.RoleUser, Content: what},
	}
	cctx, cancel := context.WithTimeout(ctx, phraseTimeout)
	defer cancel()
	start := time.Now()
	resp, err := b.Runner.Model.Complete(cctx, model, msgs, nil)
	run := store.AgentRun{
		Kind: "notice", Profile: p.Name, ConversationID: conv.ID, Trigger: moduleName, Model: model,
		InputSummary: truncate(what, 200), Duration: time.Since(start), Err: err,
	}
	var text string
	if err == nil {
		run.TokensIn, run.TokensOut = resp.Usage.TokensIn, resp.Usage.TokensOut
		run.Transcript = []llm.Message{{Role: llm.RoleUser, Content: what}, {Role: llm.RoleAssistant, Content: resp.Content}}
		text, err = cleanPhrase(resp.Content)
		run.Err = err
	}
	if _, rerr := b.Store.RecordAgentRun(context.WithoutCancel(ctx), run); rerr != nil {
		b.log().Error("record notice run", "err", rerr)
	}
	return text, err
}

// earlier is what was sent as a notice's earlier notices, newest last.
func (b *Bot) earlier(ctx context.Context, conv chat.Conversation, person domain.Person, moduleName string, ids []int64) []store.SentNotice {
	sent, err := b.Store.NoticeMessages(ctx, b.Transport.Name(), conv.ID, moduleName, person.ID, ids)
	if err != nil {
		b.log().Warn("earlier notices", "module", moduleName, "conversation", conv.ID, "err", err)
		return nil
	}
	if len(sent) > phraseEarlier {
		sent = sent[len(sent)-phraseEarlier:]
	}
	return sent
}

func (b *Bot) phraseSystem(ctx context.Context, p *profile.Profile, conv chat.Conversation, person domain.Person, earlier []store.SentNotice) string {
	var sb strings.Builder
	if p.System != "" {
		sb.WriteString(p.System)
		sb.WriteString("\n\n")
	}
	sb.WriteString("## Context\n")
	fmt.Fprintf(&sb, "- You are %s, a chat bot for one household, talking over %s.\n", b.botName(), b.Transport.Name())
	fmt.Fprintf(&sb, "- Now: %s (%s).\n", b.now().In(b.loc()).Format("Monday 2 January 2006, 15:04"), b.loc())
	if conv.Direct {
		fmt.Fprintf(&sb, "- This is a direct chat with %s.\n", person.Name)
	} else {
		fmt.Fprintf(&sb, "- This is a group chat; the message is for %s, so name them.\n", person.Name)
	}
	for i, r := range p.Rules {
		if i == 0 {
			sb.WriteString("- House rules for this chat:\n")
		}
		fmt.Fprintf(&sb, "  - %s\n", r.Text)
	}
	if len(earlier) > 0 {
		sb.WriteString("- What you already sent about this, oldest first:\n")
		for _, e := range earlier {
			fmt.Fprintf(&sb, "  - %s: %s\n", b.fmtWhen(e.At), oneLine(e.Body))
		}
	}
	if recent := b.recentLines(ctx, conv, earlier); recent != "" {
		sb.WriteString("- The latest messages in this chat, oldest first:\n")
		sb.WriteString(recent)
	}
	sb.WriteString(`
## Task
You're sending a message on your own, not answering one. The next message says what it must tell. Write that message as you'd send it in this chat: in your own voice and in the chat's language, one or two short sentences, plain text. Keep every fact it gives (names, times, the person's own wording of a reminder) and add none. Don't say how to react to it; that's added for you. Don't repeat the wording of what you already sent about this or of your latest messages. If you've already sent something about this (listed above), follow on from that. If nothing is listed, this is the first message about it this time: a message in the chat about the same thing was about an earlier time (a reminder that repeats, say), so don't word this as a nudge, a follow-up or a "still". Reply with only the message.`)
	return sb.String()
}

// recentLines is the chat's latest messages as "when Name: text" lines,
// leaving out the earlier notices, which are listed on their own.
// Reactions are kept, so the model sees what was already dealt with (a
// 👍 to yesterday's reminder), and times, so it can tell yesterday from
// a minute ago.
func (b *Bot) recentLines(ctx context.Context, conv chat.Conversation, earlier []store.SentNotice) string {
	logged, err := b.Store.RecentMessages(ctx, b.Transport.Name(), conv.ID, math.MaxInt64, phraseContext)
	if err != nil {
		b.log().Warn("recent messages for a notice", "conversation", conv.ID, "err", err)
		return ""
	}
	byTS := make(map[int64]store.LoggedMessage, len(logged))
	for _, m := range logged {
		byTS[m.SentTS] = m
	}
	var sb strings.Builder
	for _, m := range logged {
		when := b.fmtWhen(time.UnixMilli(m.SentTS))
		if m.Kind == "reaction" {
			verb := "reacted " + m.Reaction + " to"
			if m.Removed {
				verb = "removed their " + m.Reaction + " reaction from"
			}
			target := "an earlier message"
			if t, ok := byTS[m.TargetTS]; ok {
				target = fmt.Sprintf("%s %q", whose(t), truncate(oneLine(describeBody(t)), 80))
			}
			fmt.Fprintf(&sb, "  - %s [%s %s %s]\n", when, firstNonEmpty(m.AuthorName, "someone"), verb, target)
			continue
		}
		body := strings.TrimSpace(describeBody(m))
		if body == "" || m.Outgoing && slices.ContainsFunc(earlier, func(e store.SentNotice) bool { return e.Body == m.Body }) {
			continue
		}
		who := m.AuthorName
		if m.Outgoing {
			who = "You"
		}
		fmt.Fprintf(&sb, "  - %s %s: %s\n", when, who, oneLine(body))
	}
	return sb.String()
}

func oneLine(s string) string { return truncate(strings.Join(strings.Fields(s), " "), 200) }

// fmtWhen is "09:00" today, "Mon 7 Dec 09:00" otherwise.
func (b *Bot) fmtWhen(t time.Time) string {
	l, n := t.In(b.loc()), b.now().In(b.loc())
	if l.YearDay() == n.YearDay() && l.Year() == n.Year() {
		return l.Format("15:04")
	}
	return l.Format("Mon 2 Jan 15:04")
}

// cleanPhrase trims what the model wrote and refuses what can't be sent.
func cleanPhrase(s string) (string, error) {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		s = strings.TrimSpace(s[1 : len(s)-1])
	}
	switch {
	case s == "" || s == NoReply:
		return "", fmt.Errorf("empty message")
	case utf8.RuneCountInString(s) > phraseMaxRunes:
		return "", fmt.Errorf("message too long (%d characters)", utf8.RuneCountInString(s))
	}
	return s, nil
}
