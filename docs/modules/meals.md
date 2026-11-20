# meals

The meal-planning module, ported from the standalone `mealer`. The full
domain spec and roadmap (weekly plans, slots, check-ins, learning) is in
[`meals-spec.md`](meals-spec.md). This page covers what's built.

```yaml
modules:
  meals:
    diet: vegetarian        # seeded once into household_settings "meals.diet"
    classify_model: ""      # cheap model for ingredient labelling; empty disables labelling
    norish:
      base_url: http://127.0.0.1:3031
      requests_per_hour: 350 # norish allows 500/h per key
      sync_interval: 30m
      timeout: 30s
    labels:
      threshold: 0.85       # below this, a model label counts as uncertain
      passes: 2             # classify twice and keep the stricter reading
      batch_size: 40
```

Secret: `BODI_NORISH_API_KEY` (norish → Settings → User → API keys). Use a
dedicated norish user. Without the key the module loads, but there's no
sync, and the tools work on whatever the mirror already holds.

## Tools

| Tool | |
|---|---|
| `meals.status` | mirror counts (recipes, ingredients labelled or uncertain, recipes missing a meal type), whether sync and labelling are enabled, last sync time and error |
| `meals.search_recipes` | FTS over name, tags, cuisines and ingredients; user text is quoted, so it is never FTS syntax |
| `meals.get_recipe` | details, ingredients with amounts, and a **safety verdict** for this household; accepts an id or an exact name |
| `meals.set_diet` ✎ | change the household diet; only adults (checked on `env.Person.Role`, not by the prompt) |

**Safety verdict** (`safety.go`, deterministic):

- For every ingredient label it checks the household diet, each member's
  personal diet, each member's allergens, and each child's age against the
  label's age constraints (e.g. whole nuts under 5, honey under 1).
- Missing labels, unknown diets and model labels below `threshold` make
  the recipe **uncertain**, never safe.
- The prompt context tells the model to report the verdict and never
  overrule it.

## Job

`meals.sync` runs every `sync_interval`, plus once at start:

- lists norish, fetches changed recipes and marks deleted ones;
- labels new ingredients and meal types with `classify_model` (results are
  cached; human labels are never overwritten);
- records each classification run in `agent_runs`.

Run it by hand with `bodi job meals.sync`.

## Prompt context

For profiles with meals tools: the household diet, and the rules to only
suggest recipes found with the tools and to always check the safety
verdict.

## Checks (`bodi check`)

- norish is reachable and the API key works;
- the internal tRPC procedures (`calendar.listItems`,
  `ratings.getUserRating`) that the planner will rely on respond;
- whether labelling is configured.

## Not yet ported (see the spec)

Weekly plan proposal and commit to the norish planner, slot templates,
grocery aggregation, evening check-ins via reactions, URL/photo import,
per-person learned preferences, weekly reflection. These will arrive as
more `meals.*` tools and jobs, plus `Poster` messages to the meals group.
