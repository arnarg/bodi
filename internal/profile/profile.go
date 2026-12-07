// Package profile binds conversations to agent configurations
// (docs/design.md §5): which system prompt, model, tools and reply policy
// apply where. Routing is static, from config; nothing a chat message says
// can change which profile handles it.
package profile

import (
	"fmt"
	"strings"

	"github.com/arnarg/bodi/internal/agent"
	"github.com/arnarg/bodi/internal/chat"
	"github.com/arnarg/bodi/internal/config"
	"github.com/arnarg/bodi/internal/domain"
	"github.com/arnarg/bodi/internal/rulematch"
)

// Profile is a resolved config.Profile.
type Profile struct {
	Name      string
	System    string // the profile's own prompt (personality, job)
	Model     string
	Tools     agent.Toolset
	Reply     string
	History   int
	MaxSteps  int
	Images    int // newest images shown to the model per run
	Strangers bool
	// TriggerReaction is the emoji (chat.BaseEmoji) that addresses the bot
	// when reacted to a message; "" when off.
	TriggerReaction string
	Groups          []string // group ids bound to this profile
	// Rules are the profile's own rules (config), in config order.
	Rules []Rule
}

// Rule is a resolved profile rule.
type Rule struct {
	Text string
	// Match is nil for a rule that only goes in the prompt.
	Match *rulematch.Matcher
	// From is the member whose messages it matches; "" for anyone.
	From    string
	PerHour int
}

// RuleRef names the profile rule at index i in prompts and logs:
// "house rule 2".
func RuleRef(i int) string { return fmt.Sprintf("house rule %d", i+1) }

// Router maps conversations to profiles.
type Router struct {
	list     []*Profile
	groups   map[string]*Profile // group id → profile
	dmByName map[string]*Profile // lower-case person name → profile
	dmAll    *Profile
}

// Build resolves every configured profile against the tool registry.
func Build(cfg *config.Config, reg *agent.Registry) (*Router, error) {
	r := &Router{groups: map[string]*Profile{}, dmByName: map[string]*Profile{}}
	for _, pc := range cfg.Profiles {
		ts, err := reg.Select(pc.Tools)
		if err != nil {
			return nil, fmt.Errorf("profile %s: %w", pc.Name, err)
		}
		p := &Profile{
			Name: pc.Name, System: strings.TrimSpace(pc.Prompt), Model: pc.Model, Tools: ts, Reply: pc.Reply,
			History: pc.History, MaxSteps: pc.MaxSteps, Images: deref(pc.Images), Strangers: pc.Strangers,
			TriggerReaction: chat.BaseEmoji(pc.TriggerReaction),
		}
		for j, rc := range pc.Rules {
			r := Rule{Text: strings.TrimSpace(rc.Text), PerHour: rc.PerHour}
			if rc.Match != nil {
				m, err := rulematch.Compile(rc.Match.Spec)
				if err != nil {
					return nil, fmt.Errorf("profile %s: rules[%d]: %w", pc.Name, j, err)
				}
				r.Match = m
				if !rc.Match.FromAnyone() {
					r.From = memberName(cfg, rc.Match.From)
				}
				if r.PerHour == 0 {
					r.PerHour = rulematch.DefaultPerHour
				}
			}
			p.Rules = append(p.Rules, r)
		}
		if p.Model == "" {
			p.Model = cfg.LLM.Model
		}
		if p.Reply == "" {
			p.Reply = config.ReplyAddressed // in a DM every message is addressed
		}
		for _, raw := range pc.Conversations {
			sel, _ := config.ParseSelector(raw) // validated by config.Load
			switch {
			case sel.Kind == config.SelectGroup:
				r.groups[sel.Value] = p
				p.Groups = append(p.Groups, sel.Value)
			case sel.Value == "*":
				r.dmAll = p
			default:
				r.dmByName[strings.ToLower(sel.Value)] = p
			}
		}
		r.list = append(r.list, p)
	}
	return r, nil
}

// Route returns the profile for a conversation, or nil when none is bound.
// person is the resolved sender (nil for strangers); direct chats are
// matched by person name first, then by "dm:*".
func (r *Router) Route(conv chat.Conversation, person *domain.Person) *Profile {
	if id, ok := conv.GroupID(); ok {
		return r.groups[id]
	}
	if !conv.Direct {
		return nil
	}
	if person != nil {
		if p, ok := r.dmByName[strings.ToLower(person.Name)]; ok {
			return p
		}
	}
	return r.dmAll
}

// Profiles lists every profile in config order.
func (r *Router) Profiles() []*Profile { return r.list }

// UsingModule lists the profiles that allow at least one tool of a module.
func (r *Router) UsingModule(name string) []*Profile {
	var out []*Profile
	for _, p := range r.list {
		for _, m := range p.Tools.Modules() {
			if m == name {
				out = append(out, p)
				break
			}
		}
	}
	return out
}

// memberName is the configured spelling of a member's name.
func memberName(cfg *config.Config, name string) string {
	for _, m := range cfg.Household.Members {
		if strings.EqualFold(m.Name, name) {
			return m.Name
		}
	}
	return name
}

func deref(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}
