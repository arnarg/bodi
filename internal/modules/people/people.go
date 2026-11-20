// Package people exposes the shared household registry to the model:
// read-only tools over core's persons table (docs/modules/people.md).
package people

import (
	"context"
	"encoding/json"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/arnarg/bodi/internal/agent"
	"github.com/arnarg/bodi/internal/domain"
	"github.com/arnarg/bodi/internal/module"
	"github.com/arnarg/bodi/internal/sched"
	"github.com/arnarg/bodi/internal/store"
)

// Module is the people module. It has no config.
type Module struct{ st *store.Store }

// New is the module.Factory.
func New(_ context.Context, deps module.Deps, node *yaml.Node) (module.Module, error) {
	var none struct{}
	if err := module.Decode(node, &none); err != nil {
		return nil, err
	}
	return &Module{st: deps.Store}, nil
}

func (m *Module) Name() string      { return "people" }
func (m *Module) Jobs() []sched.Job { return nil }

type personView struct {
	Name      string   `json:"name"`
	Role      string   `json:"role"`
	Age       *int     `json:"age,omitempty"`
	Allergies []string `json:"allergies,omitempty"`
	Diet      string   `json:"personal_diet,omitempty"`
	Notes     string   `json:"notes,omitempty"`
	Chats     bool     `json:"has_chat_account"`
}

func view(p domain.Person, env agent.Env) personView {
	v := personView{Name: p.Name, Role: string(p.Role), Diet: string(p.DietOverride), Notes: p.Notes, Chats: p.ChatID != ""}
	if age, ok := p.AgeYears(env.Now); ok {
		a := int(age)
		v.Age = &a
	}
	for _, a := range p.Allergies {
		v.Allergies = append(v.Allergies, strings.ReplaceAll(string(a), "_", " "))
	}
	return v
}

func (m *Module) Tools() []agent.Tool {
	return []agent.Tool{
		{
			Name:        "people.list",
			Description: "Everyone in the household: role, age, allergies, personal diet, notes.",
			Run: func(ctx context.Context, env agent.Env, _ json.RawMessage) (string, error) {
				ps, err := m.st.Persons(ctx)
				if err != nil {
					return "", err
				}
				out := make([]personView, len(ps))
				for i, p := range ps {
					out[i] = view(p, env)
				}
				return agent.JSON(out)
			},
		},
		{
			Name:        "people.whoami",
			Description: "Who the person you're talking to is.",
			Run: func(_ context.Context, env agent.Env, _ json.RawMessage) (string, error) {
				if env.Person.ID == 0 {
					return "someone who is not a household member", nil
				}
				return agent.JSON(view(env.Person, env))
			},
		},
	}
}
