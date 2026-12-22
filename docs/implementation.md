# bodi: implementation

How the design in [`design.md`](design.md) is built. Go 1.26, SQLite
(modernc, no cgo), goose migrations, sqlc queries, gomod2nix packaging.

## Package map

```
cmd/bodi/                      CLI: serve | check | tools | job <name> | signal-cli <args…>
internal/
  app/                         wiring (app.go), check/tools/job commands (commands.go), end-to-end test
  chat/                        transport-neutral types: Conversation, Message, Outgoing, Transport
    signalcli/                 signal-cli child: process.go (exec, pipes, stderr), rpc.go (JSON-RPC client),
                               transport.go (supervisor, envelope → Message, send/react/typing), wire.go
    console/                   terminal transport for development: several groups, DMs, /as, /react, /reply
  bot/                         dispatcher: resolve → route → log → per-conversation worker → agent → reply
                               (bot.go); system prompt and history rendering (prompt.go)
  agent/                       tool registry, allowlisted Toolset (tool.go), the run loop (agent.go)
  profile/                     config.Profile → Profile (toolset resolved), conversation → profile Router
  module/                      Module / Prompter / Checker / ReactionHandler / ReadHandler / Triggerer / Factory / Deps / Poster / Notifier contract
  rulematch/                   rule matchers (link hosts, attachments, keywords, regex), name folding, per-rule rate limiter
  sched/                       interval and daily jobs; outcomes stored as sync_state "job.<name>"
  config/                      YAML config, defaults, validation, selectors, secrets from env
  store/ (+ queries/)          core persistence: persons, household_settings, messages, agent_runs, sync_state
  database/ (+ migrations/)    open SQLite, goose per migration set (core: goose_db_version)
  domain/                      household vocabulary: Person, Role, DietLabel, Allergen, AgeConstraint, MealType
  llm/ (+ fake/)               OpenAI-compatible adapter (Chat Completions or Responses API); scripted fake for tests
  modules/
    people/                    read-only household tools
    memory/ (+ memorydb/, migrations/)  person and household memories, nightly consolidation job
    reminders/ (+ remindersdb/, migrations/)  per-person reminders, recurrence, dispatch job
    rules/ (+ rulesdb/, migrations/)  per-conversation rules added from chat, confirmation by 👍, triggers
    meals/                     module (meals.go), safety verdict (safety.go)
      norish/                  norish REST + internal tRPC client, rate limiter (from mealer)
      mirror/                  sync norish → local mirror, drive labelling (from mealer)
      classify/                ingredient and meal-type labelling via strict JSON schema (from mealer)
      mealstore/ (+ queries/, migrations/)  mirror + label cache tables (goose_meals)
    web/                       direct HTTP + Jina Reader fetch, Jina Search tools
nix/module.nix                 NixOS module
package.nix, flake.nix         gomod2nix build
prompts/                       example profile prompts
bodi.example.yaml              annotated example config
```

Dependency direction: `cmd → app → {bot, modules, chat/*, sched, profile}
→ {agent, store, module} → {chat, domain, llm, config}`. Modules import
core packages, never each other.

## Message flow

1. **Receive.** `signalcli.Transport.Receive` starts the child process and
   runs `runOnce` until it exits, then restarts with backoff. The client's
   `readLoop` reads stdout line by line:
   - responses (`id`, no `method`) go to the waiting `Call`;
   - `receive` notifications go into a 1024-slot channel.

   A dispatcher goroutine drains the channel. It waits for the first
   `getUserStatus` (the bot's ACI) before dispatching, then converts each
   envelope with `toMessage`:
   - mentions are rendered from UTF-16 offsets;
   - `Addressed` is set by a mention or quote of the bot, or by a direct chat;
   - read receipts become a `chat.Message` with only `Sender` and `Read`
     (the sent timestamps); delivery receipts, typing and group updates
     are dropped;
   - in linked test mode, sync messages and echoes of the bot's own sends
     are handled.

   The result goes to `bot.Handle`.
2. **Handle** (on the dispatcher goroutine, so it must be quick):
   - resolve the sender to a `domain.Person` by ACI, then number (or by
     name on the console);
   - a read receipt from a known person goes to `routeRead` (notices with
     those timestamps → the module's `ReadHandler`) and stops there.
     `routeRead` and `routeReaction` run on the notice goroutine
     (`handleNotices`, in arrival order), not here: a handler may send a
     phrased notice, which takes a model call;
   - `Router.Route` returns the profile; no profile means ignore (logged
     once);
   - strangers get one refusal in a DM and are never triggers;
   - `Store.RecordMessage` (with `context.WithoutCancel`) dedups on
     `(transport, conversation, author, timestamp)` and returns the log id;
   - a household member's reaction with the profile's `trigger_reaction`
     emoji (compared without skin tones or U+FE0F) is enqueued; other
     reactions and empty messages stop here;
   - everything else is enqueued on the conversation's worker (64 slots;
     overflow drops the trigger, but the message is already logged).
     A stranger's message is enqueued only when it has a voice message to
     transcribe; it never triggers a run.
3. **Worker** (one goroutine per conversation, created on first use):
   - drains everything queued into a batch;
   - transcribes each new voice message (see below), so every voice
     message is in the log as text whether or not a run sees it. In a
     group, a transcript whose first three words include `bot_name` or one
     of `bot_aliases` (case and accents folded: `Bóði` reads `bodi`) marks
     the message addressed;
   - resolves trigger reactions: the message reacted to is looked up in
     the log and becomes the item, addressed, on behalf of its author (or
     of the person reacting, if the author isn't a household member).
     Reactions to the bot's own messages, to unlogged messages, or to
     messages a `chat` run has already answered (an `ok` run whose
     `trigger` is that message) are dropped;
   - picks the trigger: the last item that is addressed (or any item,
     under `always`/`auto`);
   - answers `ping` directly;
   - otherwise turns the typing indicator on and builds `agent.Env` with
     the trigger's sender;
   - builds the system prompt (`prompt.go`) and the history: the newest
     `history` messages up to the batch's last log id, plus the bot's own
     messages, rendered as `Name: text`, `[Name reacted 👍 to Arnar's
     message "…"]` and `[replying to your message "…"]`. Attachments
     read `[sent a photo]` or `[sent a file: menu.pdf]`; the newest
     `images` photos are fetched with `Transport.GetAttachment` and sent
     as image parts, older ones read `[sent a photo (not shown)]`. Voice
     messages (audio attachments) are transcribed when they arrive, or the
     first time they are in a history if that failed, by `llm.transcribe.model` (`POST /audio/transcriptions`
     with base64 JSON, or a multipart file upload with
     `llm.transcribe.upload: multipart`; a `transcribe` agent run) on
     `llm.transcribe.base_url` with the key in `llm.transcribe.api_key_env`
     when set, else the chat API and key. A `base_url` of its own may go
     without a key (a local server such as CrispASR). The transcript is kept on the attachment in
     `attachments_json` and reads `[voice message] what they said`;
     without a transcribe model or on failure (retried next run) it reads
     `[sent a voice message (…)]`;
   - runs the agent and records the run;
     For a trigger reaction, the message reacted to is put first in the
     history when it's older than the window, and the system prompt says
     who reacted to which message;
   - sends the reply (quoting the trigger if the group moved on, or always
     for a trigger reaction) unless it is empty or `NO_REPLY`, and logs it.

   Panics are recovered per batch. `Serve` closes every queue when the
   transport stops and waits for the workers to drain.
4. **Agent** (`agent.Runner.Run`):
   - calls the model with the toolset's schemas;
   - for each tool call, looks up the wire name *in the toolset only*,
     validates the JSON, and runs the tool with a timeout and panic
     recovery;
   - appends the results and repeats;
   - the final step goes out without tools.

## Data model

All tables live in one SQLite file (`<data_dir>/bodi.db`, WAL, foreign
keys on).

| Table | Owner | Notes |
|---|---|---|
| `persons` | core | seeded from `household.members` on every start (config wins); `chat_id` unique |
| `household_settings` | core | JSON values with provenance (`config`, `person:<id>`); `SeedSetting` writes only if missing, so changes made from chat survive restarts |
| `messages` | core | only bound conversations; `author_name` snapshot; `profile`; unique on the transport ref |
| `agent_runs` | core | kind (`chat`, `classify_ingredients`, …), profile, conversation, transcript JSON, tokens, duration |
| `sync_state` | core | key/value: job outcomes (`job.meals.sync`), cursors |
| `notices` | core | messages sent through `Notifier`: module, conversation, timestamp, person; routes reactions back to the module |
| `memories` | memory | `scope` person/household, `person_id` owner, `source` explicit/inferred, `saved_by`, `conversation_id` + `profile` provenance; replaced `notes` (moved over by its first migration) |
| `memory_cursors` | memory | per conversation: the last message id `memory.consolidate` has read |
| `reminders` | reminders | `person_id` FK, `conversation_id` to fire in, `due_at`/`anchor_at`, `repeat_json`, `status`, `follow_up_times`/`follow_up_after_s` |
| `rules` | rules | per `(transport, conversation_id)`: `body`, `match_json` (normalized matcher), `from_person`, `per_hour`, `added_by`, `status` pending/active, `notice_id` of the confirmation, `fired_count`/`last_fired_at` |
| `firings`, `firing_messages` | reminders | one row per time a reminder was sent: outcome, pending snooze or follow-up, follow-ups sent; the notices sent for it and when each was read |
| `mirror_recipes`, `mirror_recipe_ingredients`, `mirror_fts`, `ingredient_labels` | meals | derived from norish; safe to rebuild |

Migrations: `internal/database/migrations` (core, table `goose_db_version`),
`internal/modules/memory/migrations` (`goose_memory`),
`internal/modules/reminders/migrations` (`goose_reminders`),
`internal/modules/rules/migrations` (`goose_rules`) and
`internal/modules/meals/mealstore/migrations` (`goose_meals`). Queries are
written for sqlc (`sqlc.yaml` has one entry per package), and the
generated code is committed. After changing a migration or a `query.sql`,
run `go tool sqlc generate`. Hand-written SQL lives only where sqlc can't
model it (FTS5 in `mealstore/mirror.go`).

## Configuration

See [`../bodi.example.yaml`](../bodi.example.yaml).

- **Core sections:** `data_dir`, `listen_addr`, `timezone`, `bot_name`,
  `bot_aliases`, `household`, `llm` (`base_url`, `api`, `model`, `transcribe`), `chat`,
  `signal`, `profiles`.
- **Module sections:** `modules.<name>`, decoded by the module with unknown
  keys rejected.
- **Profile fields:** `name`, `conversations`, `prompt` | `prompt_file`
  (relative to the config file), `model` (default `llm.model`), `tools`,
  `reply`, `history` (40), `max_steps` (8), `images` (4; 0 for models
  without image input), `allow_strangers`, `trigger_reaction`, `rules`
  (strings, or `{text, match, per_hour}`; unknown keys in a rule are
  errors).
- **Secrets come from the environment:** `BODI_LLM_API_KEY` (and the
  variable `llm.transcribe.api_key_env` names, if set), and per
  module e.g. `BODI_NORISH_API_KEY` and `BODI_JINA_API_KEY`. A missing secret disables only
  the capability that requires it; it doesn't fail startup. The exception is the transcription key with a
  `llm.transcribe.base_url` of its own: it's sent without one. With no LLM key the bot answers `ping` and
  explains that it has no model.
- **Environment substitution** (`config/env.go`): any scalar value may
  reference `${NAME}` (an error if unset) or `${NAME:-default}`; write
  `$${` for a literal `${`. This keeps identifiers out of the
  world-readable Nix store, next to the secrets in the `EnvironmentFile`:

  ```yaml
  signal: {account: "${BOT_NUMBER}"}
  household:
    members: [{name: Arnar, chat_id: "${ARNAR_ACI}"}]
  profiles:
    - {name: meals, conversations: ["group:${MATUR_GROUP_ID}"], tools: ["meals.*"]}
  ```

  - Substitution runs on the parsed YAML tree, one value at a time: an
    env value can't inject YAML structure, and map keys are never
    expanded.
  - Unquoted values are re-typed afterwards, so `requests_per_hour:
    ${RATE}` still decodes as an int.
  - A bare `$` (e.g. in a prompt) is left alone.
  - `modules:` sections are covered too, since they're decoded from the
    same tree.
  - Every missing variable is reported with its line number.
  - In Nix, escape the dollar: `"\${BOT_NUMBER}"`.
  - Prompt files are not expanded.
- **Startup validation:** member names, allergens and diets; selectors
  well-formed and unique; `dm:<name>` naming a real member; reply policy;
  bounds; tool patterns that match at least one tool; tool names
  prefixed with their module.

## Adding a module

1. Create `internal/modules/<name>/` with a `New(ctx, module.Deps,
   *yaml.Node) (module.Module, error)`:
   - decode the config section with `module.Decode` onto defaults;
   - run migrations with `database.MigrateFS(ctx, deps.DB, fs,
     "goose_<name>")`.
2. Return tools named `<name>.<tool>`:
   - write the JSON Schema for the parameters;
   - decode arguments with `agent.Args[T]` (rejects unknown fields);
   - return JSON with `agent.JSON`;
   - set `Mutates` on tools that change state;
   - use `env.Person` for anything person-scoped;
   - put how to use the tool in `Guidance` ("- " lines): it's shown only
     to profiles that allow that tool.
3. Optionally implement `Prompter` (context for profiles using the
   module) and `Checker` (for `bodi check`). Return `Jobs()` named
   `<name>.<job>`. Post to the module's groups with `deps.Post`, or to
   one person's conversation with `deps.Notify` (design §6.3); give the
   notice a `Phrase` when it's sent from a job or a reaction, so core
   words it in the profile's voice. To act on
   reactions to what `Notify` sent, keep the returned `NoticeID` and
   implement `ReactionHandler`. To wake the bot for messages nobody
   addressed to it, implement `Triggerer` (keep it to a cache lookup).
4. Register the factory in `app.Factories`. If it has sqlc queries, add an
   entry to `sqlc.yaml`.
5. Enable it under `modules:` and allow its tools in a profile. Check the
   result with `bodi tools`.

## Testing

`go test ./...` needs no network, no Signal and no LLM.

| Test | Covers |
|---|---|
| `app/app_test.go` | End-to-end through the real wiring with the console transport and a scripted fake model: routing to two profiles, the per-profile tools and models offered, a model calling an existing tool outside its allowlist (rejected, state unchanged), person-scoped memories, strangers refused once and not logged, `ping`, and the system prompt content. Also: a typo in a tool pattern fails startup, `modules.notes` fails with a pointer to `modules.memory`, and the rules module is wired (triggers, reactions, prompt, job). |
| `chat/signalcli` | The test binary doubles as a fake signal-cli (`TestMain` + `BODI_FAKE_SIGNAL_CLI`) speaking JSON-RPC on stdio. Covers envelope conversion (mentions with astral-plane emoji, quotes, reactions, DMs, delivery receipts dropped, read receipts passed on), argv, a handler that replies from inside the handler, process exit and restart, RPC errors, and linked-device sync filtering. |
| `bot` | Unrouted groups ignored and not logged; messages arriving mid-run batched into one run with history bounded by log id; `addressed` vs `auto` + `NO_REPLY`; house rules and module rules waking the bot (from, per-hour limit, strangers, addressed messages skip them), the "you weren't addressed" line, tool guidance only for allowed tools. |
| `modules/rules` | Confirmation by the author's 👍 only, 👎 drops; pending rules never trigger; `from: me`; children, direct chats, unknown match fields, caps; the dry run refusing broad matchers (30-day window); `set_limit` and the per-hour limit; expiry; `confirm: false`. |
| `rulematch` | Host normalization and subdomains, `www.` links, keyword folding and transcripts, attachment kinds, descriptions, the sliding-hour limiter. |
| `modules/web` | Direct HTML/text extraction, JavaScript-shell and HTTP-error fallback to fake Jina Reader, Jina Search JSON/headers/limits, UTF-8 truncation, config validation, and private/special-purpose address rejection before direct or Jina requests. All tests use local fake servers. |
| `modules/memory` | Moving notes over (ids kept, tables dropped); who sees which memory in direct chats, the group a memory came from and other groups; hidden ids look missing; children and household memories; caps; consolidation with a fake model: the prompt, operations outside the chat's scope dropped, explicit memories never deleted, duplicates dropped, no call without new messages from people, cursor unmoved on failure, profiles without memory skipped, a backlog spread over nights. |
| `agent` | Glob selection, typo detection, name validation, allowlist enforcement, panic and bad-argument handling, the last step without tools, UTF-8-safe truncation. |
| Others | `config` (validation, prompt files, profile rules), `profile` (routing precedence), `sched` (daily times across days, panics recorded, intervals), `store` (seeding, settings seeded once, history bounds), `reminders`, `meals` (safety verdict), plus mealer's tests for norish, mirror, classify and mealstore. |

The suite passes with `-race` (needs cgo; `nix shell nixpkgs#gcc`).

## Deployment (NixOS)

```nix
{
  imports = [ bodi.nixosModules.default ];
  services.bodi = {
    enable = true;
    # BODI_LLM_API_KEY, BODI_NORISH_API_KEY, plus BOT_NUMBER, ARNAR_ACI, MATUR_GROUP_ID
    environmentFile = "/nix/persist/etc/bodi/env";
    settings = {
      timezone = "Atlantic/Reykjavik";
      signal.account = "\${BOT_NUMBER}";
      llm.model = "…";
      household.members = [ { name = "Arnar"; chat_id = "\${ARNAR_ACI}"; } ];
      profiles = [
        { name = "meals"; conversations = [ "group:\${MATUR_GROUP_ID}" ]; prompt_file = ./prompts/meals.md; tools = [ "meals.*" "people.list" ]; }
        { name = "assistant"; conversations = [ "dm:*" ]; prompt_file = ./prompts/assistant.md; tools = [ "memory.*" "people.*" ]; }
      ];
      modules = { meals = { diet = "vegetarian"; classify_model = "…"; }; memory = { consolidate_model = "…"; }; };
    };
  };
}
```

What the module sets up:

- One service, running as the static user `bodi`, with state in
  `/var/lib/bodi` (mode `0700`). The `signal-cli/` subdirectory holds the
  account keys: back it up.
- It fills in `data_dir`, `chat.transport = "signal"`, `signal.command` (a
  store path) and `signal.config_dir`.
- Nix paths in settings (`prompt_file`) are copied to the store.
- Hardening: `ProtectSystem=strict`, an empty capability set, restricted
  address families, and more. It does not use `MemoryDenyWriteExecute`,
  because the JVM's JIT needs W+X pages.
- A `bodi` wrapper on `PATH`, for admin commands. It passes the generated
  config and loads the environment file (so `${…}` references resolve).
  Run it with `sudo`: it reads the env file as root, then drops to the
  `bodi` user with `runuser`, so signal-cli's files keep the right owner.

```sh
systemctl stop bodi
sudo bodi signal-cli register --voice     # captcha: see signal-cli docs
sudo bodi signal-cli verify 123456
sudo bodi signal-cli setPin 1234-5678     # registration lock
sudo bodi signal-cli updateProfile --given-name Bodi
# add the bot to a group from a phone, then:
sudo bodi signal-cli -o json listGroups   # ids to bind in profiles
sudo bodi check                            # LLM config, tools per profile, norish, signal groups
systemctl start bodi
```

Packaging:

- `nix build .#bodi`; the deps are in `gomod2nix.toml`. After changing Go
  dependencies, run `gomod2nix generate` in `nix develop`.
- Verified on 2026-11-20: the package builds, the module evaluates in a
  throwaway NixOS system, and the binary loads the config the module
  generates.

## Operations

- **Logs:** JSON on stderr (journald). In console mode they go to
  `<data_dir>/bodi.log`. Useful messages:
  - `ignoring conversation not bound to any profile` (with the group id
    and title);
  - `message from unknown sender`;
  - `agent: model called a tool outside the profile's allowlist`;
  - `signal-cli exited; restarting`;
  - lines prefixed `signal-cli` (its own stderr).
- **Health:** `GET /healthz` on `listen_addr` returns `{ok, transport,
  signal_cli: {up, since, restarts}}`, or 503 while signal-cli is down.
- **Inspecting runs:** `sqlite3 /var/lib/bodi/bodi.db "select created_at,
  profile, outcome, tokens_in, tokens_out, error from agent_runs order by
  id desc limit 20"`.
- **Running a job by hand:** `bodi job meals.sync`.
- **Keep signal-cli current.** Signal's servers reject clients that are a
  few months out of date. Follow nixpkgs.
