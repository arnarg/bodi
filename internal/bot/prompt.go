package bot

import (
	"context"
	"fmt"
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
func (b *Bot) systemPrompt(ctx context.Context, p *profile.Profile, env agent.Env) (string, error) {
	var sb strings.Builder
	if p.System != "" {
		sb.WriteString(p.System)
		sb.WriteString("\n\n")
	}
	sb.WriteString("## Context\n")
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
	sb.WriteString("- This is a phone chat: keep replies short, plain text, no markdown tables or headings.\n")
	if len(p.Tools.Tools()) > 0 {
		sb.WriteString("- Use your tools for facts instead of guessing; never invent tool results.\n")
	}
	if p.Reply == config.ReplyAuto && !env.Conversation.Direct {
		fmt.Fprintf(&sb, "- You see every message in this group. If the latest messages don't need anything from you, answer exactly %s.\n", NoReply)
	}
	for _, name := range p.Tools.Modules() {
		pr, ok := b.Prompters[name]
		if !ok {
			continue
		}
		text, err := pr.Prompt(ctx, env)
		if err != nil {
			b.log().Warn("module prompt failed", "module", name, "err", err)
			continue
		}
		if text = strings.TrimSpace(text); text != "" {
			fmt.Fprintf(&sb, "\n## %s\n%s\n", name, text)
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

// history renders the conversation's recent log as model messages.
func (b *Bot) history(ctx context.Context, p *profile.Profile, conv chat.Conversation, upTo int64) ([]llm.Message, error) {
	if p.History == 0 {
		return nil, nil
	}
	logged, err := b.Store.RecentMessages(ctx, b.Transport.Name(), conv.ID, upTo, p.History)
	if err != nil {
		return nil, err
	}
	byTS := map[int64]store.LoggedMessage{}
	for _, m := range logged {
		byTS[m.SentTS] = m
	}
	out := make([]llm.Message, 0, len(logged))
	for _, m := range logged {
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
				target = fmt.Sprintf("%s %q", whose(t), truncate(t.Body, 80))
			}
			text = fmt.Sprintf("[%s %s %s]", m.AuthorName, verb, target)
		case "attachment":
			text = fmt.Sprintf("%s: [sent an attachment]", m.AuthorName)
		default:
			text = m.AuthorName + ": " + m.Body
			if m.ReplyToTS != 0 {
				if t, ok := byTS[m.ReplyToTS]; ok {
					text = fmt.Sprintf("%s: [replying to %s %q] %s", m.AuthorName, whose(t), truncate(t.Body, 80), m.Body)
				}
			}
		}
		out = append(out, llm.Message{Role: llm.RoleUser, Content: text})
	}
	return out, nil
}

// whose describes a quoted or reacted-to message from the model's side.
func whose(m store.LoggedMessage) string {
	if m.Outgoing {
		return "your message"
	}
	return firstNonEmpty(m.AuthorName, "someone") + "'s message"
}
