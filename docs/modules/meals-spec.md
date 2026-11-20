# Meals module: domain spec (carried over from mealer)

> **Status of this document.** This is mealer's design (2026-11-12), kept as
> the domain spec and roadmap for bodi's `meals` module. bodi supersedes
> the parts about process structure and chat plumbing:
>
> - §3 Architecture and §10 Deployment: meals is a module inside bodi, not
>   its own binary. See [`../design.md`](../design.md) §3 and §6.
> - §5.1 and §5.1a (signal-cli daemon over HTTP, one household group in the
>   transport): replaced by bodi's supervised `signal-cli jsonRpc` child
>   and profile routing. See [`../design.md`](../design.md) §4 and §5.
> - §5.2 serialization, §6.1 runtime and §6.3 prompt assembly: provided by
>   bodi core (per-conversation workers, the shared agent loop, and module
>   prompt fragments). See [`../implementation.md`](../implementation.md).
> - Tool names in §6.2 become `meals.<tool>` and are opted into per profile.
>
> Everything about norish, the mirror, labelling, the validator, slots,
> the weekly plan flow, check-ins, memory and learning still applies.
> Code comments in `internal/modules/meals/` that say "meals spec §N"
> point here. What's built so far: [`meals.md`](meals.md).

---


A household meal-planning agent that uses **norish** as its recipe/planner/grocery backend and **Signal** (via `signal-cli`) as its only user interface. It is a re-platforming of the `meallm` spec (`~/Code/meallm/docs/design.md`): the brain (agent loop, deterministic validator, per-person memory) carries over; the recipe store, plan calendar, grocery list and the web UI are replaced by norish and a Signal group.

Status: draft, 2026-11-12; decisions from the first review are folded in (§12). Targets norish `v0.26.1-beta` (running on `r4s`) and signal-cli `0.14.x`.

---

## 1. Goals

1. **A plan shows up every week without anyone asking.** Breakfast, lunch and dinner, for the slots the household actually needs planned. It's posted to the household Signal group, accepted with one reply (or by silence), then written to the norish planner.
2. **Talk to it like a person.** "Craving Mexican on Thursday", "we have a lot of potatoes", "Leo hated the dal", or a pasted recipe URL. All of these happen in the group chat.
3. **Learns each member.** Per-person profiles (adults *and* children who have no phone or norish account), with allergies (hard), dislikes and likes (soft), learned from chat and reactions, all with provenance.
4. **Grounded and safe.** Every planned meal is a real norish recipe. Allergies, diet, and child age-safety are enforced by deterministic Go code, never by the prompt.
5. **norish stays the household's recipe app.** Everything the agent finds or imports lands in norish and is useful without the agent. Humans can still edit the norish planner by hand, and the agent notices.

### Non-goals (for now)

- No web UI of its own (an optional read-only status page at most, later).
- No nutrient accounting; "balance" stays coarse and category-level, as in meallm §7.1.
- One household, one Signal group.

---

## 2. What changes from meallm

| meallm component | mealer | Notes |
|---|---|---|
| Recipe cache + extraction pipeline (`internal/recipes`: fetch, JSON-LD parse, S2 extract, normalize) | **norish** (`POST /recipes/import/url`, its own parser + Obscura renderer + AI fallback) | mealer keeps a read-only **mirror** of norish recipes for search and validation (§4.3) |
| `plans` / `planned_meals` as the committed calendar | **norish planner** (`/planned-recipes`) | Drafts and versioning stay in mealer; only committed plans are written to norish |
| Shopping list generator | **norish groceries** (`POST /groceries`, merges same-name items) | |
| Pantry table | norish pantry (staples) + mealer "use-up" notes ("lots of potatoes") | norish's pantry is a staples list with no amounts or dates; short-lived "use this up" notes stay in mealer |
| templ/HTMX/SSE web UI, chat page, option groups, digest screen, inbox | **Signal group** | Option groups become numbered lists or Signal polls; the digest becomes a weekly message; tool cards are dropped |
| Agent loop, tool registry, prompt assembly | **Kept**, tools re-pointed at norish + Signal | |
| Deterministic validator (`internal/services/validator`, 10 rules) | **Kept almost verbatim** | Input changes from local recipe rows to mirror rows |
| `Quantity` value type | Kept (for grocery aggregation before `POST /groceries`) | |
| Persons, learned preferences, fast lane, reflection | **Kept, simplified** (§7) | Confirmation moves from a digest screen into chat with an undo |
| System One (Jev) classifiers | **Dropped** | Ingredient labels come from the main model's structured output, cached the same way (§6.5) |
| 7 dinner slots | **Up to 21 slots/week** (breakfast, lunch, dinner) | Which slots get planned, and what's fixed on which day, is configured or learned (§5.4) |
| Household diet = vegetarian, hard-coded | **Setting, changeable from chat** | Same strictest-tier rank check; per-person override possible (§7.2) |
| SQLite, single Go binary, goose, sqlc | Kept | |

Reuse plan: start a new Go module in this repo and copy across `internal/domain`, `internal/services/validator`, `internal/services/quantity.go`, `internal/llm` (S2 adapter + fake), and `internal/recipes/classify.go`. Don't fork the whole meallm tree; the UI and the extraction pipeline are most of it and are not needed.

---

## 3. Architecture

```
 Signal group "🍽 Matur"                         norish (r4s, podman)
   ▲  │                                             ▲
   │  ▼                                             │ REST /api/v1 (x-api-key)
┌──────────────┐  JSON-RPC  ┌───────────────────────┴─────────────────────────┐
│ signal-cli   │◄──────────►│ mealer (Go, single binary)                      │
│ daemon --http│  SSE events│                                                 │
│ 127.0.0.1    │            │  signal/   ─ inbound events → conversation queue│
└──────────────┘            │  agent/    ─ tool loop, prompt assembly         │
                            │  tools/    ─ norish, mirror, memory, plan, chat │
                            │  validator ─ deterministic hard constraints     │
                            │  norish/   ─ API client + mirror sync           │
                            │  jobs/     ─ weekly plan, check-ins, reflection,│
                            │              mirror sync                        │
                            │  store/    ─ SQLite (memory, drafts, mirror)    │
                            └──────────────┬──────────────────────────────────┘
                                           │ OpenAI-compatible API
                                           ▼
                                   LLM (hosted; OpenRouter etc.)
                                   + web search API (recipe discovery)
```

### 3.1 System-of-record split

| Data | Owner | Why |
|---|---|---|
| Recipes (content, images, tags, cuisines, ingredients) | norish | It's the recipe app; humans curate there |
| Committed weekly plan | norish | Shows up in the norish app and its CalDAV feed |
| Grocery list | norish | Same |
| Household members, allergies, dislikes/likes, notes | mealer | norish allergies are per *account*; kids have no account. Norish allergy tags can be imported once as a seed |
| Per-person ratings and feedback events | mealer | Norish ratings are one per account; optionally mirror an aggregate (§4.5) |
| Learned preferences, planning rules | mealer | |
| Plan drafts, versions, rationale | mealer | Norish has no draft concept |
| Chat transcript, agent runs | mealer | |
| Ingredient safety/diet labels | mealer | Keyed by norish `ingredientId` where present, else by normalized name |
| Recipe mirror (derived) | mealer (cache) | Search, validation and rate-limit budget (§4.3) |

**Principle:** mealer never writes to norish data it didn't create, except (a) importing recipes, (b) adding a `mealer` tag to imports, (c) the grocery items it adds. When it replaces a plan, it deletes only planner items whose IDs it recorded when creating them.

---

## 4. norish integration

### 4.1 API surface (v0.26.1-beta, public OpenAPI under `/api/v1`)

Auth uses an API key from a dedicated norish user (e.g. "Mealer") in the household. Send it as `x-api-key`. **Limit: 500 requests/hour per key**, with `429` + `Retry-After` when exceeded.

| Need | Endpoint | Notes |
|---|---|---|
| List/search recipes | `POST /recipes/search` | `search`, `searchFields`, `tags`, `categories`, `minRating`, `maxCookingTime`, cursor paging; returns `averageRating`, `pantryCoverage`, `version` |
| Recipe detail | `GET /recipes/{id}` | ingredients (`ingredientId`, amount, unit, `foods`), steps, tags, cuisines, times, nutrition estimate |
| Edit recipe | `PATCH /recipes/{id}` | optimistic `version`; used only to add a `mealer` tag |
| Import from URL | `POST /recipes/import/url` → `GET /recipes/import/status/{id}?wait=` | returns `exists` for duplicates; `forceAI` for messy pages |
| Import from text | `POST /recipes/import/paste` | for photographed or pasted recipes (vision-transcribed by mealer first) |
| Create recipe | `POST /recipes` | for agent-composed recipes (rare; must be marked as such) |
| Planner read | `GET /planned-recipes/today`, `/week`, `/month` | **current period only**, server timezone |
| Planner write | `POST /planned-recipes {date, slot, recipeId}`, `DELETE /planned-recipes/{itemId}` | `slot` ∈ Breakfast/Lunch/Dinner/Snack |
| Groceries | `GET/POST /groceries`, `PATCH …/done`, `DELETE`, stores | POST splits and merges by food name |

The spec is OpenAPI **3.1** (`"type": ["string","null"]`), which `oapi-codegen` doesn't support. The Go client is therefore **hand-written** for the dozen endpoints mealer uses (`internal/norish`). A copy of the pinned spec is vendored at `internal/norish/testdata/openapi.json`, and tests check that every path and field the client uses still exists in it. Bump both on a norish upgrade.

### 4.2 Gaps and workarounds

| Gap | Workaround |
|---|---|
| **Can't read the planner for an arbitrary range** (only the current week/month) | Use norish's internal tRPC `calendar.listItems({startISO, endISO})` (§4.6). If it fails, fall back to the IDs mealer recorded itself plus `/week` and `/month`. |
| **No public ratings endpoint** | Ratings live in mealer per person. The household aggregate is mirrored to norish via tRPC `ratings.rate` (§4.6), so norish's `minRating` and sorting stay meaningful. |
| **No "exclude ingredient" search filter, no ingredient-level search over the full corpus** | The local mirror (§4.3) does all filtering; norish search is used only for mirror sync |
| **Rate limit 500/h** | Mirror + incremental sync; the agent never calls norish search per turn |
| Recipes created by humans in norish have no safety labels yet | Mirror sync triggers label classification for new ingredients; unlabeled = quarantined while a child or allergy exists (meallm fail-closed rule) |

### 4.3 Recipe mirror

A local SQLite projection of norish recipes: `id, version, name, description, url, categories, tags, cuisines, total_minutes, servings, avg_rating, rating_count, image, ingredients[] (norish ingredientId, name, amount, unit), steps_text, synced_at` + FTS5 over name/tags/cuisines/ingredients.

- **Sync job** every 30 min, plus on demand after an import. Each run lists the whole library with `POST /recipes/search` (200 per page, cursor = offset). A 1000-recipe library is 5 requests. It compares each `version` with the mirror and calls `GET /recipes/{id}` only for new or changed recipes. Recipes missing from a *complete* listing are marked `gone`. There's no separate nightly pass, because listing everything is cheap. Each recipe is committed as soon as it's fetched, so an interrupted first sync resumes where it stopped.
- First sync of a large library may need several hours to stay under the rate limit. Budget the client at about 350 req/h, leaving headroom for interactive use.
- The validator and the `search_recipes` tool read the mirror only. Labels (diet, age safety, allergen tags) are joined from mealer's `ingredient_labels` table.

### 4.4 Plan write-back

1. Weekly draft is accepted (§5.5) → for each planned slot, `POST /planned-recipes {date, slot: Breakfast|Lunch|Dinner, recipeId}` → store the returned id on `planned_meals.norish_item_id`. `skip` slots write nothing. `leftovers` slots write the source dinner's recipe again, so the norish planner shows what is eaten.
2. Later swap → `DELETE` the old item id, `POST` the new one.
3. **Reconciliation** (hourly during the active week): read `/week` and diff against mealer's view.
   - Human removed or replaced a mealer item in norish → record a `swapped_out` / `human_edit` event (learning signal) and adopt the human's choice. Never fight it.
   - Human added items on other slots → leave them alone, but include them in context ("Friday lunch already has pizza").

### 4.5 Groceries

After commit, aggregate ingredients across the week's recipes using `Quantity` (same-type sums only, as in meallm). Each recipe is scaled to its planned servings: a dinner that feeds a `leftovers` lunch is scaled up, and the leftovers slot itself adds nothing. Then drop items norish already considers pantry staples (`pantryCoverage` and the pantry list where available) and anything in the "already have" notes from chat. POST the rest to `/groceries` **automatically** on commit, and post a one-line note in the group ("Added 23 items to the grocery list"). Record created grocery ids. A later swap adds the new items and removes ones no longer needed, but never removes items already marked done. Breakfast staples that repeat all week (milk, bread) are aggregated across the week like everything else.

### 4.6 Internal tRPC calls (approved, best-effort)

norish's web app talks to `/api/trpc` with superjson encoding. The same API key authenticates there because better-auth runs with `enableSessionForAPIKeys`. mealer uses exactly two procedures:

| Procedure | Call | Use |
|---|---|---|
| `calendar.listItems` | `GET /api/trpc/calendar.listItems?input={"json":{"startISO":…,"endISO":…}}` | Read any planner range (next week, month boundaries) |
| `ratings.rate` | `POST /api/trpc/ratings.rate` body `{"json":{"recipeId":…,"rating":1-5}}` | Mirror the household aggregate rating |

Both sit behind a small `norish.Internal` interface. A contract test runs at startup and in CI against the pinned norish version. On failure, mealer logs it, falls back (§4.2) and keeps working. Re-check both on every norish upgrade.

### 4.7 Online discovery → norish

`find_recipes_online(query)`:

1. Web search: SearXNG, Brave Search API or Kagi, behind an interface. Optionally restrict to a configured list of preferred sites.
2. Pick up to 3–5 candidate URLs, skipping URLs already in the mirror.
3. `POST /recipes/import/url` for each, then poll status with `wait`.
4. Mirror the result, classify new ingredients, and PATCH a `mealer` tag (plus a `mealer:untried` tag that is removed after it's cooked once).
5. The recipe is now plannable, subject to the validator, like any other.

Imports are cheap but clutter norish. Rule: the agent only imports what it is about to *propose*, and imported-but-never-chosen recipes get a `mealer:unused` tag after 4 weeks so humans can bulk-clean them.

---

## 5. Signal integration

### 5.1 signal-cli setup

- `signal-cli -a +<bot number> daemon --http=127.0.0.1:8080 --receive-mode=on-start` as a systemd service on r4s.
  - `POST /api/v1/rpc`: JSON-RPC (`send`, `sendReaction`, `sendTyping`, `sendPollCreate`, `sendPollTerminate`, `listGroups`, `getAttachment`, …)
  - `GET /api/v1/events`: SSE stream of incoming envelopes. Reconnect with `Last-Event-ID`; the daemon keeps the last 1000 events. mealer persists the last processed event id and also dedups by `(sender, timestamp)`.
- **Dedicated phone number** for the bot (prepaid SIM or a number that can take a voice verification call). Linking signal-cli as a secondary device of someone's account would make the bot speak as that person, so don't.
- Polls need signal-cli ≥ 0.13.23. Check that the nixpkgs version is new enough; package it if not.
- **Why HTTP JSON-RPC** over the alternatives: a unix socket gives file-permission access control but no event replay. One-shot `signal-cli send` pays JVM startup per call. D-Bus is clunky from Go. `signal-cli-rest-api` is an extra container wrapping the same JSON-RPC. The HTTP endpoint has **no auth**, so it must stay bound to `127.0.0.1`. Signal's servers reject outdated clients after a few months, so keep signal-cli current.
- SSE payload: `event: receive`, `id: <daemon-start-ms>-<seq>`, `data: {"account": …, "envelope": {source*, sourceName, timestamp, dataMessage | syncMessage.sentMessage | …}}`. Event ids restart with the daemon, so an unknown id replays the whole buffer and mealer dedups by `(sender, timestamp)`.

### 5.1a Chat transports

The agent never talks to Signal directly. It sees a `chat.Transport` interface:

```go
type Transport interface {
    Receive(ctx context.Context, h func(context.Context, Message) error) error // blocks; h is called sequentially
    Send(ctx context.Context, m Outgoing) (MessageRef, error)
    React(ctx context.Context, conv Conversation, target MessageRef, emoji string) error
    Typing(ctx context.Context, conv Conversation, on bool) error
}
```

`Message` is transport-neutral: conversation (group or direct), sender identity + display name, text, sent-at, optional reply-to ref, optional reaction (emoji, target ref, removed), attachments, and whether the bot was mentioned. `MessageRef` is `(author id, timestamp)`, which is Signal's natural message id.

| Transport | Use |
|---|---|
| `signal` | Production: signal-cli JSON-RPC + SSE (§5.1) |
| `console` | Development without a phone number: a terminal chat. `/as <name>` switches speaker, `/react <n> <emoji>` reacts to message *n*, `/reply <n> <text>` quote-replies |

**Development without a bot number:**
- The console transport covers phases 0–1.
- Real Signal can be tried early by **linking** signal-cli to your own account (`signal-cli link`) and using a test group. In that mode your own messages arrive as `syncMessage.sentMessage`, so the transport has an `accept_sync_messages` switch. It ignores the timestamps of messages mealer sent itself. The bot speaks as you, so use this only for testing.
- For the real number, a prepaid SIM is most reliable. A landline can work with voice verification. VoIP numbers are often refused. Registration needs a captcha. Set a registration-lock PIN afterwards.

### 5.2 Conversation model

- **One household group** containing the adults and the bot. Direct messages to the bot are also accepted and routed to the same household memory, with replies going to the DM.
- **Identity:** map Signal ACI/number → `person`. Children are persons without a Signal identity; messages attribute feedback to them by name ("Leo loved it").
- **When to respond:** every group message goes into the transcript. The agent may decide to stay silent (a `no_reply` outcome) for human-to-human chatter ("ok I'll pick up milk"). It always answers when @-mentioned, quote-replied, or DM'd. Household volume is low, so cost isn't a concern.
- **Serialization:** one worker per conversation. Messages that arrive mid-run are queued and fed into the next turn together. Plan mutations carry `base_version` (meallm §2.2), so two adults replying at once can't corrupt a draft.
- **Typing indicator** while the agent runs (`sendTyping`); replies quote the message they answer when the group has moved on.

### 5.3 Mapping the meallm UI vocabulary onto Signal

| meallm block | Signal rendering |
|---|---|
| Prose bubble | Plain message (short; Signal is a phone UI) |
| Option group (pick a recipe for a slot) | **Numbered list** with one-line why per option; reply "2" or quote-reply. For whole-household decisions (e.g. "which of these for Saturday?") a **Signal poll** (`sendPollCreate`), closed by the bot when decided |
| Questionnaire (yes/no) | Question + "reply 👍 / 👎" reaction convention |
| Tool marker / tool card | Omitted. Optional one-line "🔎 searching…" only for slow (>5 s) operations such as imports |
| Plan panel | The weekly plan message (§5.5) + the norish planner itself (link to norish) |
| Undo pill | "undo" as a reply to the confirmation message; the agent reverts the draft version |
| Digest screen | Weekly "what I learned" message with numbered items; reply "no 2" to veto (§7.3) |
| Check-in (2 taps) | Evening message per meal, answered with reactions (§5.6) |

### 5.4 Slots: three meals a day, some fixed

A week has up to 21 slots (Mon–Sun × Breakfast/Lunch/Dinner, which are norish's own slot names). Most households don't want 21 independent choices, so each `(weekday, meal)` has a **slot template**:

| Mode | Meaning | Example |
|---|---|---|
| `plan` | The agent picks a recipe | Weeknight dinners |
| `fixed` | A rule decides it. Either a specific recipe, a tag/category ("pizza", "soup"), or a small rotation set | Friday dinner = pizza; weekday breakfast = rotate {oats, yoghurt bowl, eggs on toast} |
| `leftovers` | Eaten from the previous dinner (or a named slot). The source dinner's servings are scaled up | Tue–Thu lunch = last night's leftovers |
| `skip` | Not planned (school, work canteen, eating out) | Weekday kid lunch |

**Defaults on day one:** dinner = `plan` every day, lunch = `leftovers` on weekdays and `plan` on weekends, breakfast = `fixed` rotation (empty until it learns some breakfasts; it asks once). All of it is changeable from chat.

**Learning the templates (the "fixed nights" requirement):**

- *Explicit:* "Fridays are pizza night" or "we don't need weekday lunches" → `note_fact(kind=slot_template)` → applied immediately with undo (§7.2).
- *Inferred:* the weekly reflection (§7.3) looks for recurring patterns in what was actually eaten. Sources are committed plans that weren't swapped, human edits in the norish planner, and swap requests (e.g. 3 of the last 4 Fridays ended up as pizza; weekday lunches keep getting deleted in norish). It **proposes** a template change in the weekly message ("Friday looks like pizza night. Make it fixed? 👍"); it never switches silently.
- Templates are rules the validator enforces (§6.4). A one-off override ("no pizza this Friday, we have guests") is a `week_note` and wins for that week only.

**Per-meal planning parameters** (household settings, also learnable): effort ceiling, repeat window, whether exploration counts, servings. Defaults: breakfasts may repeat freely and don't count toward the exploration minimum or balance rules; lunches use a 2-week repeat window; dinners keep meallm's rules (4-week repeat window, ≥2 new recipes per week, balance coverage).

**Recipe meal type:** norish `categories` (Breakfast/Lunch/Dinner/Snack) are used when set. Otherwise mirror sync classifies suitable meal types once and caches the result (§6.5). It never writes those categories back to norish.

### 5.5 Weekly plan flow

1. **Saturday 10:00** (configurable): the planning run fills every `plan` slot and resolves `fixed`/`leftovers` slots (agent loop → validator → revise, ≤25 iterations). Inputs: the mirror, memory, slot templates, the week's notes ("away Wednesday"), and use-up notes.
2. Posts to the group. Dinners get the attention; fixed/routine slots are collapsed:
   ```
   🗓 Week 47 — proposal
   Mon  D: Red lentil dal (35 min) · Leo liked it last time
   Tue  D: Halloumi traybake (30 min) · new
   Wed  D: — (you're out)
   Thu  D: Black bean tacos (25 min) · you asked for Mexican
   Fri  D: Pizza night 🍕
   Sat  L: Shakshuka · D: Mushroom stroganoff (50 min) · new
   Sun  L: Pancakes · D: Roast veg & halloumi
   Lunches Mon–Fri: leftovers · Breakfasts: oats ×3, yoghurt ×2, eggs ×2

   Reply to change anything ("swap Tue", "something faster Fri"),
   or 👍 to lock it in. I'll lock it in Sunday 12:00 if I don't hear back.
   ```
3. Replies → swaps through the same agent and validator → the bot posts a compact diff ("Tue → Gnocchi with peas"). It doesn't edit the original message; diffs keep the history readable.
4. 👍 from any adult, or the deadline, → commit to norish (§4.4) → groceries added automatically (§4.5).
5. During the week, the same chat handles changes ("swap tonight and tomorrow"); committed changes are written through to norish and the grocery list immediately.

Autonomy setting: `approve` (default above) or `auto` (commit immediately and post a summary).

### 5.6 Daily touchpoints (all optional, configurable)

- **Morning (~08:00):** "Tonight: Black bean tacos, 25 min. Take the tortillas out of the freezer." Only when there's something to say (prep, defrost, long cook time).
- **Evening check-in (~20:30):** one message per day covering that day's non-routine meals. Usually that's just dinner, plus a weekend lunch if it was planned: "How was the dal? 👍 / 👎 · ❌ = didn't make it". Fixed breakfasts and leftovers aren't checked in; feedback on them arrives as free text when it happens ("we're sick of oats"). A reaction from an adult is attributed to them. A text reply ("Leo wouldn't touch it, too spicy") is parsed into per-person events. Silence is recorded as `unknown`, a weak signal, unlike meallm's inferred skips; norish has no "cooked" flag to cross-check.

### 5.7 Inbound content handling

| Message | Handling |
|---|---|
| Recipe URL | Import to norish, mirror it, reply with name + time + any safety flags ("contains honey, flagged for Leo"). Ask whether to plan it. |
| Photo of a recipe (cookbook page) | Fetch the attachment, vision model → text → `POST /recipes/import/paste` |
| Voice note | (later) transcription → treat as text |
| Free text | Agent turn |

---

## 6. Agent

### 6.1 Runtime

meallm §4.1's hand-rolled tool loop, unchanged in shape: OpenAI-compatible Chat Completions via `openai-go`, `maxIters` 25, token budget, every run recorded in `agent_runs`. Output goes to Signal, not SSE. Each run's final text is sent as one message (or a few short ones); there is no token streaming to the chat.

### 6.2 Tools

| Tool | Backed by | Notes |
|---|---|---|
| `search_recipes(query, filters)` | mirror (FTS + label filters) | returns cards with history stats (last cooked, per-person ratings) |
| `get_recipe(id)` | mirror (refresh from norish if stale) | |
| `find_recipes_online(query, n)` | web search + norish import (§4.7) | budgeted: max N imports per run |
| `import_recipe_url(url)` | norish import | |
| `get_household()` | mealer | persons, ages, allergies, dislikes, diet, effort budgets |
| `get_preferences()` / `get_history(weeks)` | mealer | learned prefs; meallm `HistoryStats` |
| `get_week_context(week)` | mealer + norish (`calendar.listItems`) | slot templates, existing norish planner items, away days, guests, use-up notes |
| `draft_plan(slots[])` | validator | slots are `(date, meal)`; `fixed`/`leftovers` slots may be omitted and are filled from templates; returns violations, same as meallm |
| `swap_meal(slot, recipe_id, base_version)` | drafts (+ norish write-through if committed) | |
| `commit_plan(version)` | validator → norish planner | fails closed |
| `sync_groceries(plan_id)` | norish groceries | called automatically by `commit_plan` and `swap_meal`; exposed for "redo the grocery list" |
| `note_fact(kind, person?, content, structured)` | memory | preference, dislike, like, allergy and diet (both require confirmation, §7.2), slot template ("Fridays are pizza"), week note ("away Wed"), use-up note |
| `ask_poll(question, options)` | signal-cli `sendPollCreate` | sparingly |

The agent's reply text is the message. No "send message" tool is needed except for polls.

### 6.3 Prompt assembly

Same structure as meallm §4.3: role/tone (short, phone-sized messages, numbered options rather than open questions) → household + persons → active learned prefs → planning rules → seasonal brief → this week's context → autonomy mode → guardrail notice → recent transcript (last ~30 messages + any open draft). Chat language is **English** (prompts, replies, web search queries). The `language` setting exists so this can change later, but nothing else depends on it.

### 6.4 Validator

Port `internal/services/validator`, feeding it mirror rows plus `ingredient_labels`. Rules: slots filled, recipe exists and isn't `gone`, diet rank, **allergies absolute**, child age-safety, fail-closed on unlabeled ingredients, repeat window, exploration minimum, effort ceilings, custom rules, balance coverage.

Changes for mealer:

- **Per-meal scoping.** Repeat window, exploration, effort ceilings and balance rules take their parameters per meal type (§5.4). Balance and exploration count dinners (and planned weekend lunches) only.
- **Meal-type fit.** A recipe in a slot must be suitable for that meal (norish category or cached classification).
- **Slot templates.** `fixed` slots must match their rule; `skip` slots must be empty; a `leftovers` slot must point at an earlier planned meal in the same plan.
- **Respect human planner items.** Don't plan a slot where a human already put something in norish.
- **Diet per eater.** The household diet is the default; a person's override tightens it, never loosens it, for shared meals. Rank check as in meallm, against the strictest diet among the people eating.

### 6.5 Ingredient labeling

Run on every new norish ingredient seen during mirror sync. Key on norish `ingredientId` (norish already canonicalizes ingredient names and aliases), falling back to normalized `ingredientName`.

Labels: strictest-tier diet, age-safety constraints, allergen families (gluten, dairy, egg, peanut, tree nut, sesame, soy, fish, shellfish, …, matching the household's declared allergies). Each label is stored with confidence and model version. Per **recipe** (not ingredient), the same pass classifies meal-type suitability when norish categories are empty.

The classifier is the main OpenAI-compatible endpoint (OpenRouter) with JSON-schema structured output and a cheap model. Requests are batched (≈50 ingredients per call), and the model is asked for a confidence per label. Go validates the schema and applies meallm §4.6's per-stake thresholds and fail-closed rules. Jev is not used; the `Classifier` interface keeps that door open.

Because self-reported LLM confidence is less calibrated than Jev's, safety labels are more conservative. Anything allergen- or age-safety-relevant below threshold, or where the model disagrees with a second cheap pass, is quarantined. The bot then asks in chat ("Is 'stock cube' vegetarian in what you buy?"). The answer is stored as a human-confirmed label that no later sweep overrides.

---

## 7. Memory & learning

### 7.1 Layers (from meallm §5, trimmed)

- **Episodic:** `messages` (full transcript incl. reactions), `meal_events` (per person: liked/disliked/skipped/swapped_out/human_edit + note), `plan_drafts`.
- **Semantic:** `learned_preferences` (person-scoped or household, `kind`, natural-language `content` + `structured_json`, confidence, `source_message_ids` / `source_event_ids`, active).
- **Procedural:** `slot_templates` (§5.4) and `planning_rules` ("no fish two days in a row"), optionally validator-enforced.

### 7.2 Writing memory from chat (replaces the pending-confirmation gate)

- The agent calls `note_fact` when someone states something durable ("Leo doesn't eat mushrooms", "we're doing meatless Mondays").
- The bot acknowledges inline with undo: *"Noted: Leo dislikes mushrooms (I'll avoid them, not ban them). Reply 'undo' to drop it."* Explicit statements apply immediately; there's no digest round trip.
- **Allergies and diet are hard constraints** and never apply from inference alone. For an allergy, the bot asks "Is that an allergy (never serve) or a dislike?" and only a clear adult "allergy" creates the constraint. For diet, the household diet is a setting: seeded from config on first run (`vegetarian` for this household), changeable from chat ("we're going vegan for January") after an explicit adult confirmation, and optionally time-boxed. Per-person diet overrides work the same way. Changing diet is logged with who confirmed it.
- Tone: the main model judges sarcasm in context. "That dal was criminal, again please" is positive. No separate classifier.

### 7.3 Weekly reflection (Sunday evening)

A cheap model over the week's events and messages produces corroborations, decays, new *inferred* preferences, conflicts, rule proposals and **slot-template proposals** (meallm §5.3 schema + `slot_template_proposals`). It posts **one** message, only if there's something to say:

```
📒 This week I learned
1. Leo seems to dislike spicy food (2 meals flagged) → I'll keep his dishes mild
2. You liked both new traybakes → more of those
3. Friday has been pizza 3 weeks running → make it a fixed pizza night?
Reply "no 1" to undo, "yes 3" to accept a proposal.
```

Inferred items apply with lower confidence and decay as in meallm (+0.15 per corroboration, −0.05/week, deactivate below 0.2). Conflicts with an active preference above 0.6 are asked about, never silently overwritten.

### 7.4 Fast lane

meallm §5.4, triggered by check-in replies: "too spicy" → spice cap for 14 days, "kid wouldn't eat" → recipe down-weight for that person, 👍 + "again!" → boost.

---

## 8. Data model (SQLite, sketch)

```sql
persons(id, name, role adult|child, birthdate, signal_aci NULL, norish_user_id NULL,
        notes_text, allergies_json, diet_override NULL)
household_settings(key, value_json)   -- diet (+ confirmed_by, until), timezone, language=en,
                                      -- plan_day/time, commit_deadline, per-meal params
                                      -- (effort, repeat window, exploration, servings),
                                      -- autonomy, checkin times
slot_templates(weekday, meal, mode plan|fixed|leftovers|skip, rule_json, source config|chat|inferred,
               confidence, source_message_ids_json, active, PRIMARY KEY(weekday, meal))

-- norish mirror (derived; safe to rebuild)
mirror_recipes(norish_id PK, version, name, url, categories_json, tags_json, cuisines_json,
               total_minutes, servings, avg_rating, rating_count, image, steps_text,
               meal_types_json, meal_types_source norish|classified,
               status active|gone, imported_by_mealer, synced_at)
mirror_recipe_ingredients(norish_recipe_id, ord, ingredient_key, norish_ingredient_id, name,
                          amount, unit)
mirror_fts USING fts5(...)
ingredient_labels(ingredient_key PK, diet_label, age_safety_json, allergens_json,
                  confidence, source model|human, model, prompt_version, classified_at)
sync_state(key, value)                -- cursors, last full sync, signal last_event_id

-- planning
plans(id, week_start, status draft|committed|archived, version, signal_message_ts)
plan_drafts(plan_id, version, created_by, snapshot_json, rationale_json, created_at)
planned_meals(id, plan_id, date, meal breakfast|lunch|dinner, mode, norish_recipe_id NULL,
              leftovers_of NULL, servings, norish_item_id NULL, status)
week_notes(id, week_start, kind away|guest|use_up|craving, person_id NULL, content, expires_at)
grocery_items(id, plan_id, norish_grocery_id, name, amount, unit, from_meal_ids_json)

-- feedback & memory
messages(id, signal_ts, sender_person_id NULL, direction in|out, kind text|reaction|poll_vote|attachment,
         body, quote_ts NULL, reaction_target_ts NULL, plan_id NULL, run_id NULL)
meal_events(id, planned_meal_id, person_id NULL, event, rating NULL, note, source_message_id, created_at)
learned_preferences(... as meallm, + source_message_ids_json)
fast_lane_prefs(... as meallm)
planning_rules(... as meallm)
agent_runs(... as meallm)
```

---

## 9. Jobs

| Job | When | Does |
|---|---|---|
| Mirror sync | every 30 min; nightly full | §4.3, + label new ingredients |
| Planner reconcile | hourly during the active week | §4.4 step 3 |
| Weekly plan | Sat 10:00 | §5.5 |
| Auto-commit | Sun 12:00 | commit if still a draft (approve mode), then sync groceries |
| Morning note | daily 08:00 | only if there's prep to mention |
| Evening check-in | daily 20:30 | check-in for the day's non-routine meals |
| Reflection | Sun 19:00 | §7.3 |
| Housekeeping | nightly | expire fast-lane prefs and week notes, tag unused imports |

All times are in household timezone. Note that norish computes "week" in **its server timezone**, so make sure the container has `TZ` set.

---

## 10. Deployment (r4s, NixOS)

- `mealer`: Go binary (arm64 cross-compile is trivial), systemd service, state in `/nix/persist/var/lib/mealer/mealer.db`. Secrets go in an env file alongside norish's: norish API key, OpenRouter key, search API key (once chosen).
- Reach norish at `http://127.0.0.1:3031` (the published port; `/api/v1` and `/api/trpc`); no Tailscale hop.
- LLM: `openai-go` with `option.WithBaseURL("https://openrouter.ai/api/v1")`. Model per run kind is config: a strong model for `weekly_plan`/`chat`, a cheap one for `classify`/`reflection`.
- `signal-cli`: systemd service, data dir under `/nix/persist/var/lib/signal-cli`, HTTP bound to `127.0.0.1` only. It's a JVM process. Check RAM headroom on r4s next to norish + postgres + valkey + obscura + open-webui.
- Add a `nixosModules.mealer` to this repo's flake and import it from `~/Code/config/hosts/r4s`.
- Health: mealer exposes `/healthz` on localhost; signal-cli `/api/v1/check`. Optional: alert into the Signal group itself when norish is unreachable during a planning run.

---

## 11. Build phases

| Phase | Scope | Done when |
|---|---|---|
| **0. Plumbing** | Repo scaffold (Go, sqlc, goose, flake + NixOS module); hand-written norish client + `Internal` tRPC client with contract checks; mirror sync + ingredient/meal-type classification; `chat.Transport` with `console` and `signal` (RPC + SSE with resume) implementations; message log; person registry seeded from config; fixed commands (`ping`, `status`, `whoami`) | `status` in the console (and later in Signal) answers "how many recipes do we have?" from the mirror |
| **1. Planner** | Port validator (+ per-meal scoping, slot templates, meal-type fit), domain, `llm`; agent loop + read tools; default slot templates; weekly draft posted to Signal; commit to norish planner; automatic groceries; reconcile | A valid 3-meal week appears in Signal on Saturday, and in norish + the grocery list after 👍 |
| **2. Conversation** | Swaps, week notes (away/cravings/use-up), URL import, online discovery + import, polls, undo, DMs | A week is steered entirely from Signal |
| **3. Feedback & memory** | Check-ins via reactions/replies, per-person events, `note_fact` with undo, allergy/diet confirm flow, fast lane, weekly reflection incl. slot-template proposals, ratings mirror | Week 2's plan visibly reflects week 1's feedback |
| **4. Extras** | Grocery swap diffs (remove no-longer-needed items); morning notes; photo → paste import; voice notes | Mid-week swaps keep the grocery list right without manual edits |

---

## 12. Decisions & open questions

Decided 2026-11-12:

| # | Question | Decision |
|---|---|---|
| 1 | Chat language | English |
| 2 | Bot phone number | Arnar will get a dedicated number |
| 3 | Which meals | Breakfast, lunch and dinner. Fixed nights/slots are **learned** (slot templates, §5.4) |
| 4 | Household diet | Vegetarian, as a **config setting that can also be set/changed from chat** with confirmation (§7.2) |
| 5 | LLM | Any OpenAI-compatible endpoint, OpenRouter by default |
| 6 | System One (Jev) | Dropped; main-model structured output for labels (§6.5) |
| 7 | Groceries | Added automatically on commit and kept in sync on swaps (§4.5) |
| 8 | Internal tRPC | Approved as best-effort: `calendar.listItems`, `ratings.rate` (§4.6) |

Still open:

1. **Web search provider** for recipe discovery: self-hosted SearXNG (free, runs on r4s) vs. Brave Search API / Kagi (paid, better results). It's behind an interface, so this can wait until phase 2.
2. **Default slot templates.** Are the day-one defaults in §5.4 right (weekday lunch = leftovers, breakfast = rotation)? Do the kids eat lunch at school (`skip` on weekdays)?
3. **Household members.** Names, ages and known allergies to seed `persons`. It can also be done in chat on first run.
