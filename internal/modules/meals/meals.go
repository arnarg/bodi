// Package meals is the meal-planning module, ported from mealer. It
// mirrors recipes from norish (https://norish.dev), labels ingredients for
// diet, allergens and age safety with a cheap model, and exposes recipe
// search and a deterministic safety check as tools (docs/modules/meals.md).
package meals

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/creasty/defaults"
	"gopkg.in/yaml.v3"

	"github.com/arnarg/bodi/internal/agent"
	"github.com/arnarg/bodi/internal/config"
	"github.com/arnarg/bodi/internal/domain"
	"github.com/arnarg/bodi/internal/module"
	"github.com/arnarg/bodi/internal/modules/meals/classify"
	"github.com/arnarg/bodi/internal/modules/meals/mealstore"
	"github.com/arnarg/bodi/internal/modules/meals/mirror"
	"github.com/arnarg/bodi/internal/modules/meals/norish"
	"github.com/arnarg/bodi/internal/sched"
	"github.com/arnarg/bodi/internal/store"
)

// NorishAPIKeyEnv holds the norish API key.
const NorishAPIKeyEnv = "BODI_NORISH_API_KEY"

// Setting keys in core household_settings.
const (
	settingDiet   = "meals.diet"
	syncStatusKey = "job.meals.sync"
)

// Config is the `modules.meals` section.
type Config struct {
	// Diet seeds the household diet once; it can be changed from chat.
	Diet   string `default:"vegetarian" yaml:"diet"`
	Norish struct {
		BaseURL         string        `default:"http://127.0.0.1:3031" yaml:"base_url"`
		RequestsPerHour int           `default:"350" yaml:"requests_per_hour"` // norish allows 500/h per key
		SyncInterval    time.Duration `default:"30m" yaml:"sync_interval"`
		Timeout         time.Duration `default:"30s" yaml:"timeout"`
	} `yaml:"norish"`
	// ClassifyModel labels ingredients and meal types; empty disables
	// labelling (recipes sync but every ingredient stays "uncertain").
	ClassifyModel string `yaml:"classify_model"`
	Labels        struct {
		Threshold float64 `default:"0.85" yaml:"threshold"` // below: uncertain
		Passes    int     `default:"2" yaml:"passes"`       // 2 = classify twice, keep the stricter reading
		BatchSize int     `default:"40" yaml:"batch_size"`
	} `yaml:"labels"`
}

func (c *Config) validate() error {
	if _, ok := domain.ParseDietLabel(c.Diet); !ok {
		return fmt.Errorf("diet %q: want vegan, vegetarian, pescetarian or meat", c.Diet)
	}
	if c.Labels.Passes < 1 || c.Labels.Passes > 2 {
		return fmt.Errorf("labels.passes must be 1 or 2")
	}
	if c.Norish.RequestsPerHour < 1 || c.Norish.RequestsPerHour > 500 {
		return fmt.Errorf("norish.requests_per_hour must be 1..500 (norish's limit is 500/h per key)")
	}
	return nil
}

// Module is the meals module.
type Module struct {
	cfg    Config
	deps   module.Deps
	ms     *mealstore.Store
	norish *norish.Client // nil without an API key
	syncer *mirror.Syncer // nil without norish
}

// New is the module.Factory.
func New(ctx context.Context, deps module.Deps, node *yaml.Node) (module.Module, error) {
	var cfg Config
	if err := defaults.Set(&cfg); err != nil {
		return nil, err
	}
	if err := module.Decode(node, &cfg); err != nil {
		return nil, fmt.Errorf("modules.meals: %w", err)
	}
	if err := cfg.validate(); err != nil {
		return nil, fmt.Errorf("modules.meals: %w", err)
	}
	if err := mealstore.Migrate(ctx, deps.DB); err != nil {
		return nil, err
	}
	diet, _ := domain.ParseDietLabel(cfg.Diet)
	if err := deps.Store.SeedSetting(ctx, settingDiet, diet, "config"); err != nil {
		return nil, err
	}
	m := &Module{cfg: cfg, deps: deps, ms: mealstore.New(deps.DB)}

	key, err := config.Secret(NorishAPIKeyEnv)
	if err != nil {
		deps.Log.Warn("meals: norish sync disabled", "reason", err)
		return m, nil
	}
	m.norish = norish.New(norish.Options{
		BaseURL: cfg.Norish.BaseURL, APIKey: key, RequestsPerHour: cfg.Norish.RequestsPerHour, Timeout: cfg.Norish.Timeout,
	})
	m.syncer = &mirror.Syncer{Norish: m.norish, Store: m.ms, BatchSize: cfg.Labels.BatchSize, Log: deps.Log}
	switch {
	case deps.LLM == nil:
		deps.Log.Warn("meals: ingredient labelling disabled", "reason", config.LLMAPIKeyEnv+" is not set")
	case cfg.ClassifyModel == "":
		deps.Log.Warn("meals: ingredient labelling disabled", "reason", "modules.meals.classify_model is not set")
	default:
		m.syncer.Classifier = &classify.Classifier{
			Model: deps.LLM, ModelID: cfg.ClassifyModel, Passes: cfg.Labels.Passes,
			Record: func(ctx context.Context, r store.AgentRun) {
				if _, err := deps.Store.RecordAgentRun(ctx, r); err != nil {
					deps.Log.Error("record agent run", "err", err)
				}
			},
		}
	}
	return m, nil
}

func (m *Module) Name() string { return "meals" }

// Jobs: the norish mirror sync, when norish is configured.
func (m *Module) Jobs() []sched.Job {
	if m.syncer == nil {
		return nil
	}
	return []sched.Job{{
		Name: "meals.sync", Every: m.cfg.Norish.SyncInterval, AtStart: true,
		Run: func(ctx context.Context) error {
			res, err := m.syncer.Run(ctx)
			m.deps.Log.Info("meals: mirror sync finished", "result", res.String(), "err", err)
			return err
		},
	}}
}

// Prompt gives profiles with meals tools the household diet and the rules
// for recipes.
func (m *Module) Prompt(ctx context.Context, _ agent.Env) (string, error) {
	diet, err := m.diet(ctx)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf(`- The household diet is %s (members may be stricter; see the member list).
- Recipes live in norish. Only suggest recipes you found with meals.search_recipes, and refer to them by name.
- Before recommending a recipe, check it with meals.get_recipe. Its "safety" verdict is computed by code from allergies, diets and ages: report problems and uncertain ingredients plainly, and never call a recipe safe when the verdict says otherwise.`, diet), nil
}

func (m *Module) diet(ctx context.Context) (domain.DietLabel, error) {
	var d domain.DietLabel
	if _, err := m.deps.Store.Setting(ctx, settingDiet, &d); err != nil {
		return "", err
	}
	if d == "" {
		d, _ = domain.ParseDietLabel(m.cfg.Diet)
	}
	return d, nil
}

// Tools: read-only recipe access plus one mutating tool (set_diet).
func (m *Module) Tools() []agent.Tool {
	return []agent.Tool{
		{
			Name:        "meals.status",
			Description: "How many recipes are mirrored from norish, how many ingredients are labelled, and when the last sync ran.",
			Run:         func(ctx context.Context, _ agent.Env, _ json.RawMessage) (string, error) { return m.status(ctx) },
		},
		{
			Name:        "meals.search_recipes",
			Description: "Full-text search over the household's norish recipes (name, tags, cuisines, ingredients). Returns ids and names.",
			Parameters: json.RawMessage(`{"type":"object","properties":{
				"query":{"type":"string","description":"words to match, e.g. \"lentil curry\""},
				"limit":{"type":"integer","minimum":1,"maximum":25,"description":"default 10"}},
				"required":["query"],"additionalProperties":false}`),
			Run: m.searchRecipes,
		},
		{
			Name:        "meals.get_recipe",
			Description: "A recipe's details, ingredients and a safety verdict for this household (diet, allergies, child age safety).",
			Parameters: json.RawMessage(`{"type":"object","properties":{
				"id":{"type":"string","description":"recipe id from meals.search_recipes, or the exact recipe name"}},
				"required":["id"],"additionalProperties":false}`),
			Run: m.getRecipe,
		},
		{
			Name:        "meals.set_diet",
			Description: "Change the household diet. Only when an adult explicitly asks for it.",
			Mutates:     true,
			Parameters: json.RawMessage(`{"type":"object","properties":{
				"diet":{"type":"string","enum":["vegan","vegetarian","pescetarian","meat"]}},
				"required":["diet"],"additionalProperties":false}`),
			Run: m.setDiet,
		},
	}
}

func (m *Module) status(ctx context.Context) (string, error) {
	st, err := m.ms.Stats(ctx, m.cfg.Labels.Threshold)
	if err != nil {
		return "", err
	}
	out := map[string]any{
		"recipes":                   st.ActiveRecipes,
		"recipes_deleted_in_norish": st.GoneRecipes,
		"ingredients":               st.Ingredients,
		"ingredients_labelled":      st.LabeledIngredients,
		"ingredients_uncertain":     st.UncertainIngredients,
		"recipes_missing_meal_type": st.RecipesMissingMealTypes,
		"norish_sync_enabled":       m.syncer != nil,
		"labelling_enabled":         m.syncer != nil && m.syncer.Classifier != nil,
	}
	if raw, _ := m.deps.Store.SyncState(ctx, syncStatusKey); raw != "" {
		var last sched.Outcome
		if json.Unmarshal([]byte(raw), &last) == nil {
			out["last_sync"] = last.At.In(m.deps.Location).Format(time.DateTime)
			if last.Error != "" {
				out["last_sync_error"] = last.Error
			}
		}
	}
	return agent.JSON(out)
}

func (m *Module) searchRecipes(ctx context.Context, _ agent.Env, raw json.RawMessage) (string, error) {
	args, err := agent.Args[struct {
		Query string `json:"query"`
		Limit int    `json:"limit"`
	}](raw)
	if err != nil {
		return "", err
	}
	if args.Limit <= 0 || args.Limit > 25 {
		args.Limit = 10
	}
	hits, err := m.ms.SearchMirror(ctx, args.Query, args.Limit)
	if err != nil {
		return "", err
	}
	if len(hits) == 0 {
		return "no recipes match", nil
	}
	type hit struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	out := make([]hit, len(hits))
	for i, h := range hits {
		out[i] = hit{h.NorishID, h.Name}
	}
	return agent.JSON(out)
}

func (m *Module) getRecipe(ctx context.Context, env agent.Env, raw json.RawMessage) (string, error) {
	args, err := agent.Args[struct {
		ID string `json:"id"`
	}](raw)
	if err != nil {
		return "", err
	}
	d, ok, err := m.ms.FindRecipe(ctx, args.ID)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", fmt.Errorf("no recipe %q; search first", args.ID)
	}
	diet, err := m.diet(ctx)
	if err != nil {
		return "", err
	}
	people, err := m.deps.Store.Persons(ctx)
	if err != nil {
		return "", err
	}
	ings := make([]string, len(d.Ingredients))
	for i, ing := range d.Ingredients {
		s := ing.Name
		if ing.Amount != nil {
			s = strings.TrimSpace(fmt.Sprintf("%g %s %s", *ing.Amount, ing.Unit, ing.Name))
		}
		ings[i] = s
	}
	out := map[string]any{
		"id": d.NorishID, "name": d.Name, "description": d.Description, "servings": d.Servings,
		"total_minutes": d.TotalMinutes, "meal_types": d.MealTypes, "tags": d.Tags, "cuisines": d.Cuisines,
		"rating": d.AvgRating, "ingredients": ings, "url": d.URL,
		"safety": Assess(d, diet, people, env.Now, m.cfg.Labels.Threshold),
	}
	if d.Gone {
		out["deleted_in_norish"] = true
	}
	return agent.JSON(out)
}

func (m *Module) setDiet(ctx context.Context, env agent.Env, raw json.RawMessage) (string, error) {
	args, err := agent.Args[struct {
		Diet string `json:"diet"`
	}](raw)
	if err != nil {
		return "", err
	}
	d, ok := domain.ParseDietLabel(args.Diet)
	if !ok {
		return "", fmt.Errorf("unknown diet %q", args.Diet)
	}
	if env.Person.Role != domain.RoleAdult {
		return "", fmt.Errorf("only adults can change the household diet")
	}
	if err := m.deps.Store.SetSetting(ctx, settingDiet, d, fmt.Sprintf("person:%d", env.Person.ID)); err != nil {
		return "", err
	}
	return "household diet is now " + string(d), nil
}

// Check probes norish, including the internal tRPC procedures mealer
// relies on, without changing anything.
func (m *Module) Check(ctx context.Context) []module.Check {
	if m.norish == nil {
		return []module.Check{{Name: "norish", Skip: true, Info: NorishAPIKeyEnv + " is not set"}}
	}
	var out []module.Check
	add := func(name string, err error, info string) bool {
		c := module.Check{Name: name, OK: err == nil, Info: info}
		if err != nil {
			c.Info = err.Error()
		}
		out = append(out, c)
		return err == nil
	}
	c := m.norish
	add("norish reachable", c.Live(ctx), m.cfg.Norish.BaseURL)
	page, err := c.SearchRecipes(ctx, norish.SearchRequest{Limit: 1})
	info := ""
	if page != nil {
		info = fmt.Sprintf("%d recipes visible", page.Total)
	}
	if add("norish API key", err, info) {
		now := time.Now().In(m.deps.Location)
		items, err := c.Internal().ListPlannedItems(ctx, now, now.AddDate(0, 0, 13))
		add("norish trpc calendar.listItems", err, fmt.Sprintf("%d planner items in the next 2 weeks", len(items)))
		if len(page.Recipes) > 0 {
			_, err := c.Internal().GetUserRating(ctx, page.Recipes[0].ID)
			add("norish trpc ratings.getUserRating", err, "ratings router reachable")
		}
	}
	if m.syncer != nil && m.syncer.Classifier == nil {
		out = append(out, module.Check{Name: "meals labelling", Skip: true, Info: "no LLM key or classify_model"})
	} else if m.syncer != nil {
		out = append(out, module.Check{Name: "meals labelling", OK: true, Info: m.cfg.ClassifyModel})
	}
	return out
}
