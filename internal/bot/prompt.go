package bot

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/arnarg/bodi/internal/agent"
	"github.com/arnarg/bodi/internal/chat"
	"github.com/arnarg/bodi/internal/config"
	"github.com/arnarg/bodi/internal/domain"
	"github.com/arnarg/bodi/internal/llm"
	"github.com/arnarg/bodi/internal/profile"
	"github.com/arnarg/bodi/internal/store"
)

// systemPrompt is the profile's own prompt followed by core context and
// the context of every module the profile has tools from.
func (b *Bot) systemPrompt(ctx context.Context, p *profile.Profile, env agent.Env, trigger item) (string, error) {
	var sb strings.Builder
	if p.System != "" {
		sb.WriteString(p.System)
		sb.WriteString("\n\n")
	}
	sb.WriteString("## Context\n")
	if len(p.Rules) > 0 {
		sb.WriteString("- House rules for this chat (set by the admin; they win over rules added in chat):\n")
		for i, r := range p.Rules {
			fmt.Fprintf(&sb, "  - %s: %s", profile.RuleRef(i), r.Text)
			if r.Match != nil {
				fmt.Fprintf(&sb, " (wakes you for %s)", r.Match.Describe(r.From))
			}
			sb.WriteString("\n")
		}
	}
	fmt.Fprintf(&sb, "- You are %s, a chat bot for one household, talking over %s.\n", b.botName(), b.Transport.Name())
	fmt.Fprintf(&sb, "- Now: %s (%s).\n", env.Now.In(b.loc()).Format("Monday 2 January 2006, 15:04"), b.loc())
	if env.Conversation.Direct {
		fmt.Fprintf(&sb, "- This is a direct chat with %s.\n", env.Person.Name)
	} else {
		title := env.Conversation.Title
		if title == "" {
			title = "the household group"
		}
		fmt.Fprintf(&sb, "- This is the group chat %q. You're answering %s.\n", title, env.Person.Name)
	}
	if r, t := trigger.reactor, trigger.target; r != nil && t != nil {
		whose := firstNonEmpty(t.AuthorName, "someone") + "'s"
		if t.PersonID == r.ID {
			whose = "their own"
		}
		fmt.Fprintf(&sb, "- %s reacted %s to %s message %q: handle that message as if it had mentioned you. Your reply quotes it.\n",
			r.Name, p.TriggerReaction, whose, truncate(describeBody(*t), 200))
	}
	if r := trigger.rule; r != nil {
		fmt.Fprintf(&sb, "- You weren't addressed, but %s's message %q matched %s (%q). Do what that rule says and nothing more. If it doesn't apply after all, answer exactly %s.\n",
			env.Person.Name, truncate(describeBody(store.LoggedMessage{Body: trigger.msg.Text, Attachments: trigger.msg.Attachments}), 200), r.Ref, r.Text, NoReply)
	}
	persons, err := b.Store.Persons(ctx)
	if err != nil {
		return "", err
	}
	if len(persons) > 0 {
		sb.WriteString("- Household members:\n")
		for _, m := range persons {
			fmt.Fprintf(&sb, "  - %s\n", describe(m, env))
		}
	}
	sb.WriteString("- Transcript format: other people's messages are \"Name: text\"; reactions and attachments are in [brackets].\n")
	if p.Images > 0 {
		sb.WriteString("- Photos people send are attached to their messages; only the newest few are, older ones say (not shown).\n")
	}
	if b.canTranscribe() {
		sb.WriteString("- [voice message] is followed by an automatic transcript of what they said; it may mishear names.\n")
	}
	sb.WriteString("- This is a phone chat: keep replies short, plain text, no markdown tables or headings.\n")
	if len(p.Tools.Tools()) > 0 {
		sb.WriteString("- Use your tools for facts instead of guessing; never invent tool results.\n")
	}
	if p.TriggerReaction != "" {
		fmt.Fprintf(&sb, "- A %s reaction to a message asks you to handle that message.\n", p.TriggerReaction)
	}
	if p.Reply == config.ReplyAuto && !env.Conversation.Direct {
		fmt.Fprintf(&sb, "- You see every message in this group. If the latest messages don't need anything from you, answer exactly %s.\n", NoReply)
	}
	tools := p.Tools.Tools()
	for _, name := range p.Tools.Modules() {
		var parts []string
		if pr, ok := b.Prompters[name]; ok {
			text, err := pr.Prompt(ctx, env)
			if err != nil {
				b.log().Warn("module prompt failed", "module", name, "err", err)
			} else if text = strings.TrimSpace(text); text != "" {
				parts = append(parts, text)
			}
		}
		// Guidance only for the tools this profile allows.
		for _, t := range tools {
			if g := strings.TrimSpace(t.Guidance); g != "" && t.Module() == name {
				parts = append(parts, g)
			}
		}
		if len(parts) > 0 {
			fmt.Fprintf(&sb, "\n## %s\n%s\n", name, strings.Join(parts, "\n"))
		}
	}
	return sb.String(), nil
}

func describe(p domain.Person, env agent.Env) string {
	parts := []string{p.Name + " (" + string(p.Role)}
	if age, ok := p.AgeYears(env.Now); ok {
		parts[0] += fmt.Sprintf(", %d", int(age))
	}
	parts[0] += ")"
	if len(p.Allergies) > 0 {
		names := make([]string, len(p.Allergies))
		for i, a := range p.Allergies {
			names[i] = strings.ReplaceAll(string(a), "_", " ")
		}
		parts = append(parts, "allergic to "+strings.Join(names, ", "))
	}
	if p.DietOverride != "" {
		parts = append(parts, "eats "+string(p.DietOverride))
	}
	if p.Notes != "" {
		parts = append(parts, p.Notes)
	}
	if p.ID == env.Person.ID && env.Person.ID != 0 {
		parts = append(parts, "← the person you're answering")
	}
	return strings.Join(parts, "; ")
}

// maxImageBytes caps an image sent to the model (signal-cli returns it
// base64-encoded in one JSON-RPC line, and providers cap image size).
const maxImageBytes = 8 << 20

// history renders the conversation's recent log as model messages. The
// newest p.Images images are attached to their messages; older ones and
// other files are only described.
//
// pinned, when set, is a message the run answers (one a trigger reaction
// pointed at); it is put first when it is older than the recent messages.
func (b *Bot) history(ctx context.Context, p *profile.Profile, conv chat.Conversation, upTo int64, pinned *store.LoggedMessage) ([]llm.Message, error) {
	var logged []store.LoggedMessage
	if p.History > 0 {
		var err error
		if logged, err = b.Store.RecentMessages(ctx, b.Transport.Name(), conv.ID, upTo, p.History); err != nil {
			return nil, err
		}
	}
	if pinned != nil && !slices.ContainsFunc(logged, func(m store.LoggedMessage) bool { return m.ID == pinned.ID }) {
		logged = append([]store.LoggedMessage{*pinned}, logged...)
	}
	if len(logged) == 0 {
		return nil, nil
	}
	byTS := map[int64]store.LoggedMessage{}
	for _, m := range logged {
		byTS[m.SentTS] = m
	}
	// Walk newest first so the image budget goes to the latest images.
	images := make([][]llm.Image, len(logged))
	notes := make([][]string, len(logged))
	said := make([][]string, len(logged)) // voice message transcripts
	budget := p.Images
	for i := len(logged) - 1; i >= 0; i-- {
		m := logged[i]
		if m.Outgoing {
			continue
		}
		for j, a := range m.Attachments {
			if a.AudioFormat() != "" {
				// Transcribed in place: byTS shares the slice, so quotes of
				// this message see the transcript too.
				note, text := b.voiceMessage(ctx, p, conv, m, j)
				notes[i] = append(notes[i], note)
				if text != "" {
					said[i] = append(said[i], text)
				}
				continue
			}
			img, note := b.loadAttachment(ctx, conv, a, &budget)
			if img != nil {
				images[i] = append(images[i], *img)
			}
			notes[i] = append(notes[i], note)
		}
	}
	out := make([]llm.Message, 0, len(logged))
	for i, m := range logged {
		if m.Outgoing {
			out = append(out, llm.Message{Role: llm.RoleAssistant, Content: m.Body})
			continue
		}
		var text string
		switch m.Kind {
		case "reaction":
			verb := "reacted " + m.Reaction + " to"
			if m.Removed {
				verb = "removed their " + m.Reaction + " reaction from"
			}
			target := "an earlier message"
			if t, ok := byTS[m.TargetTS]; ok {
				target = fmt.Sprintf("%s %q", whose(t), truncate(describeBody(t), 80))
			}
			text = fmt.Sprintf("[%s %s %s]", m.AuthorName, verb, target)
		default:
			var prefix []string
			if m.ReplyToTS != 0 {
				if t, ok := byTS[m.ReplyToTS]; ok {
					prefix = append(prefix, fmt.Sprintf("[replying to %s %q]", whose(t), truncate(describeBody(t), 80)))
				}
			}
			for _, n := range notes[i] {
				prefix = append(prefix, "["+n+"]")
			}
			if len(notes[i]) == 0 && m.Kind == "attachment" {
				prefix = append(prefix, "[sent an attachment]") // logged before attachment details were kept
			}
			parts := append(prefix, m.Body)
			parts = slices.DeleteFunc(append(parts, said[i]...), func(s string) bool { return s == "" })
			text = m.AuthorName + ": " + strings.Join(parts, " ")
		}
		out = append(out, llm.Message{Role: llm.RoleUser, Content: text, Images: images[i]})
	}
	return out, nil
}

// loadAttachment fetches an image for the model while *budget lasts, and
// returns the bracketed note that stands in for the attachment in text.
func (b *Bot) loadAttachment(ctx context.Context, conv chat.Conversation, a chat.Attachment, budget *int) (*llm.Image, string) {
	if !a.IsImage() {
		return nil, "sent a file: " + firstNonEmpty(a.Filename, a.ContentType, "unknown type")
	}
	if *budget <= 0 {
		return nil, "sent a photo (not shown)"
	}
	if a.Size > maxImageBytes {
		return nil, "sent a photo (too large to show)"
	}
	data, err := b.Transport.GetAttachment(ctx, conv, a.ID)
	if err != nil {
		b.log().Warn("fetch attachment", "conversation", conv.ID, "id", a.ID, "err", err)
		return nil, "sent a photo (couldn't load it)"
	}
	if len(data) > maxImageBytes {
		return nil, "sent a photo (too large to show)"
	}
	*budget--
	ct, _, _ := strings.Cut(a.ContentType, ";")
	return &llm.Image{MIMEType: strings.ToLower(strings.TrimSpace(ct)), Data: data}, "sent a photo"
}

// describeBody is a message's text for quoting, standing in for
// attachment-only messages.
func describeBody(m store.LoggedMessage) string {
	if m.Body == "" && len(m.Attachments) > 0 {
		a := m.Attachments[0]
		switch {
		case a.IsImage():
			return "[photo]"
		case a.Transcript != "":
			return a.Transcript
		case a.AudioFormat() != "":
			return "[voice message]"
		}
		return "[file]"
	}
	return m.Body
}

// whose describes a quoted or reacted-to message from the model's side.
func whose(m store.LoggedMessage) string {
	if m.Outgoing {
		return "your message"
	}
	return firstNonEmpty(m.AuthorName, "someone") + "'s message"
}
