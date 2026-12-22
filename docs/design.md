# bodi: design

bodi is one Signal account that acts differently depending on where you
talk to it. In the family group it plans meals. In a direct chat it is a
personal assistant. More functions can be added later as modules. The name
comes from Icelandic *boði* ("messenger").

Status: 2026-11-20, first implementation. How it is built is in
[`implementation.md`](implementation.md). What works and what is next is in
[`progress.md`](progress.md).

---

## 1. Goals

1. **One bot identity, several jobs.** The household adds a single Signal
   contact. Which job it does depends on the conversation: a group is bound
   to a function, and direct chats go to a personal assistant.
2. **Features don't couple to each other or to Signal.** The meal planner
   (formerly the standalone `mealer`) shouldn't know about the assistant or
   how messages reach it, and adding a new function shouldn't mean touching
   the existing ones.
3. **Shared household knowledge.** Who lives here, who is a child, and who
   is allergic to what is known once and used everywhere. The DM assistant
   should know about the peanut allergy that the meal planner relies on.
4. **Safe by construction.** What each conversation's agent can do is
   decided in code and config, never by the prompt. Safety rules (allergies,
   diets, child age safety) are computed deterministically.
5. **Cheap to run and operate.** One process, one SQLite file, one NixOS
   service, no listening network surface besides a localhost health check.

### Non-goals (for now)

- Several households or several Signal accounts.
- Third-party or untrusted feature code.
- Features written in other languages or deployed separately.
- Starting conversations with arbitrary people. Modules may only post to
  their own group conversations, or notify a person in a conversation
  they already use with that module (§6.3).

---

## 2. How we got here

The first idea was a **router microservice**. It would own the Signal
account and expose a gRPC/mTLS API, and independent services (meals,
assistant, …) would subscribe to their conversations through it. The
router would have done routing, authorization per service, a durable inbox
per service, and sticky reply routing. It was a sound design, but it solved
problems this project doesn't have:

| Router design needed | Because | Do we have it? |
|---|---|---|
| One process owning the account, with an API in front | several processes wanting one Signal account | Only because we'd have split the services |
| gRPC contract, mTLS, certs | services across a network boundary | No: one person, one host |
| Durable per-service inboxes and cursors | services restarting independently | No: one process |
| Polyglot services | other people or languages | No: all Go |

A **modular monolith** gets the decoupling from in-process boundaries
instead (modules, profiles, a tool allowlist). It also gives things the
router couldn't: one shared people registry, in-process tool calls between
functions, and one agent loop, LLM client, transcript store and scheduler.
§9 lists what we gave up and when to revisit.

**Signal backend.** We considered [presage](https://github.com/whisperfish/presage)
(Rust, embedded library) and signal-cli. presage would avoid the JVM.
Checked in November 2026, though:

- it is git-only, with an unreleased `main`;
- libsignal-service-rs has no registration lock (issue #54, open since 2020);
- polls exist only as raw protobufs;
- it would mean a Rust rewrite of mealer's Go code.

signal-cli is mature, in nixpkgs, supports registration lock and polls, and
mealer already spoke its JSON wire format. The cost is a JVM child process
and Signal state that isn't encrypted at rest (§8).

---

## 3. Architecture

```
            Signal servers
                  ▲
                  │
   ┌──────────────┴─────────────┐  stdin/stdout, newline-delimited JSON-RPC 2.0
   │ signal-cli … jsonRpc       │◄──────────────────────────────┐
   │ (child process, JVM)       │                               │
   └────────────────────────────┘                               │
┌───────────────────────────────────────────────────────────────┴───────────┐
│ bodi (one Go process)                                                     │
│                                                                           │
│  chat/signalcli ── supervisor, RPC client, envelope → chat.Message        │
│        │                                                                  │
│        ▼                                                                  │
│  bot ── resolve sender → route to profile → log → per-conversation worker │
│        │                                                                  │
│        ▼                                                                  │
│  agent ── system prompt (profile + core context + module context)         │
│           history (message log) → model ⇄ tools (profile's allowlist)     │
│        │                                                                  │
│        ▼                                                                  │
│  modules ── people · memory · meals · reminders  tools, jobs, prompt ctx  │
│                                                                           │
│  core store: persons, household settings, message log, agent runs        │
│  sched: module jobs (interval or daily HH:MM)                             │
│  SQLite: core tables + each module's own tables                           │
└───────────────────────────────────────────────────────────────────────────┘
```

Concepts:

- **Transport** (`chat.Transport`): Signal or the development console. It
  turns platform events into transport-neutral `chat.Message`s and sends
  replies.
- **Profile**: config that binds conversations to a system prompt, model,
  reply policy and **tool allowlist**. A profile is a personality plus what
  it's allowed to do.
- **Module**: a Go package for one feature. It contributes tools, scheduled
  jobs, prompt context and health checks, and owns its tables and its
  config section.
- **Tool**: a function the model may call, named `<module>.<tool>`.
  Profiles opt in to tools by name or glob.

---

## 4. Signal

### 4.1 One account

- The bot needs a **dedicated number**: a prepaid SIM is most reliable, a
  landline can work with voice verification, and VoIP numbers are often
  refused. Linking signal-cli to someone's own account makes the bot speak
  as that person, so only do that for testing
  (`signal.accept_sync_messages`).
- Registration is a one-off: `bodi signal-cli register` / `verify`. Then
  `setPin` turns on the **registration lock**, so a SIM swap can't take
  over the bot. Set a profile name with `updateProfile`.
- Groups: a household member adds the bot. bodi never creates groups.

### 4.2 signal-cli as a supervised child over stdio

bodi starts `signal-cli --config <dir> -a <number> jsonRpc` itself and
talks newline-delimited JSON-RPC 2.0 over the child's stdin/stdout.

- **No listening port.** signal-cli's `daemon --http` has no
  authentication, so anything on the host that can reach it can send as
  the bot. With pipes, only bodi can drive the account. This is the main
  security reason for the design.
- **bodi owns the lifecycle.** It restarts the child with exponential
  backoff (1 s → 1 min) and pings it every minute with `version`. A child
  that doesn't answer within 30 s is killed and restarted. Its stderr is
  forwarded to bodi's log. `/healthz` reports whether it's up and how many
  times it has restarted.
- **Incoming messages** are `receive` notifications. The read loop never
  waits on bot code: notifications go through a buffer to a dispatcher, so
  bot code may call back into signal-cli (send a reply) without
  deadlocking. Responses are matched to calls by id, and signal-cli may
  answer out of order.
- **Durability gap.** signal-cli acknowledges a message to Signal's server
  once it has decrypted it, before bodi has stored it. If bodi crashes in
  between, the message is lost. bodi writes each message to SQLite as soon
  as it comes out of the buffer, which shrinks the window but can't close
  it. Any client that doesn't embed the protocol has this gap.
- **Only one process per data directory.** `bodi check` and
  `bodi signal-cli …` run one-shot signal-cli commands, so stop the service
  before using them. `check` uses `listGroups` rather than starting
  `jsonRpc`, so it never receives (and acknowledges) messages that nothing
  would store.

### 4.3 Identity

Senders are matched to `persons` by Signal ACI or number (`chat_id`).
Mentions and quote-replies of the bot carry only its ACI, so bodi looks it
up with `getUserStatus` before dispatching anything after startup, and
again after each signal-cli restart.

---

## 5. Conversations and profiles

### 5.1 Routing

Routing is static, set in config. Nothing in a message can change which
profile handles it.

| Selector | Matches |
|---|---|
| `group:<id>` | that Signal group (the base64 id from `listGroups`) |
| `dm:<person name>` | direct chats with that household member |
| `dm:*` | every other direct chat |

Each selector belongs to exactly one profile; config validation rejects
duplicates. A conversation bound to no profile is **ignored and not
logged**. bodi logs its id and title once, so you can bind it.

### 5.2 Who gets answered

- **Household members** (`household.members`) are answered according to
  the profile's reply policy.
- **Strangers in a bound group** are logged as context but never answered.
- **Strangers in a direct chat** get one polite refusal per bodi run and
  are not logged, unless the profile sets `allow_strangers`.

### 5.3 Reply policies

| Policy | The agent runs when… |
|---|---|
| `addressed` (default) | the bot is @-mentioned or quote-replied, a voice message calls it by name, someone reacts to a message with the profile's `trigger_reaction`, or it's a direct chat |
| `always` | any message arrives |
| `auto` | any message arrives, and the model may answer exactly `NO_REPLY` to stay silent |

Every message in a bound conversation is logged, whether or not it
triggers a run, so the agent always has the conversation as context.
Reactions are logged and shown to the model, but never trigger a run,
except the profile's `trigger_reaction` (e.g. 🤖).

Voice messages can't @-mention, so two more ways address the bot:

- **By name.** A group voice message whose first three words include
  `bot_name` or one of `bot_aliases` ("Boði, remind us…", "Hey Bodi, …")
  is addressed. Aliases cover how transcription spells the name; case and
  accents don't matter. Later in a message it's more likely talk *about*
  the bot, so it doesn't count.
- **By reaction.** A household member reacting with `trigger_reaction`
  to any logged message (a voice message, a photo, an old text) has the
  bot handle that message as if it had mentioned it: answering its
  author, quoting it in the reply, and with it in the history however
  old it is. A message a run has already answered isn't answered again.

Every voice message is transcribed when it arrives, not only when a run
needs it, so the memory module's nightly job reads what was said.
`ping` (or `@bodi ping`) is answered without a model, as a cheap liveness
check.

### 5.4 Ordering and batching

Each conversation has one worker that processes messages in order.
Messages that arrive while a run is in progress are handled together in
the next run, so two people replying at once get one coherent answer, not
two racing ones. Each run's history is bounded by the log id of the last
message in its batch, so a message is never answered by two runs. When a
group has moved on during a run, the reply quotes the message it answers.

---

## 6. Modules

### 6.1 Contract

```go
type Module interface {
    Name() string
    Tools() []agent.Tool   // "<name>.<tool>"
    Jobs() []sched.Job     // "<name>.<job>", interval or daily HH:MM
}
// optional
type Prompter        interface { Prompt(ctx, agent.Env) (string, error) }
type Checker         interface { Check(ctx) []module.Check }
type ReactionHandler interface { OnReaction(ctx, module.Reaction) error } // §6.3
type ReadHandler     interface { OnRead(ctx, module.Read) error }         // §6.3
type Triggerer       interface { Trigger(ctx, domain.Person, chat.Message) (module.Trigger, bool) } // rules
```

A module is built by a `module.Factory` from its config section under
`modules:`. The section being present enables the module, and an empty one
is fine. The factory also runs the module's migrations, which goose tracks
in a separate version table per module (`goose_<name>`). That way modules
can be added or removed without renumbering anything.

### 6.2 Boundaries

- Modules **don't import each other**. Shared state goes through core
  (persons, household settings, the message log), and capabilities are
  exposed as tools. If the assistant needs recipes, its profile allows
  `meals.search_recipes`.
- Modules keep their own tables and store, and use core's store only for
  shared parts.
- A module's prompt context is added only for profiles that allow at least
  one of its tools. A tool's `Guidance` (how to use it) is added only for
  profiles that allow that tool.
- A `Triggerer` can wake the bot for a message nobody addressed to it
  (a rule with a match, [rules](modules/rules.md)). Core asks it only in
  `addressed` profiles that use the module, only about household members'
  messages, and only when nothing in the batch was addressed.

### 6.3 Posting

A module may post unprompted in two ways, so "only reply in your own
conversations" holds for scheduled messages too:

- **`Poster`** (e.g. a weekly plan) sends to the **groups** bound to
  profiles that use the module, never to direct chats or arbitrary
  recipients.
- **`Notifier`** (e.g. a reminder) sends to **one conversation on behalf
  of one person**. Core delivers only when that conversation is bound to a
  profile using the module and the person has written there before.
  Otherwise it returns `module.ErrNotAllowed`. So a direct chat can only
  be the person's own. Modules take the conversation id from `agent.Env`,
  never from model input.

Both write to the message log, so later runs see what was posted.

**Notices in the bot's voice.** A module can't see profiles, so it can't
write in the personality a profile's prompt gives the bot. A
`module.Notice` therefore carries plain `Text` and, optionally, a
`Phrase`: what to say, with every fact the message must carry ("Remind
Arnar of: bake bread"). Core then makes one small model call
(`llm.notice_model`, default the profile's model) with the profile's
prompt, its house rules and the chat's last few messages, and sends
`Prefix` + the answer + `Suffix`. A notice can name `Earlier` notices it
follows on from (a reminder's earlier nudges); the model sees what they
said however much was said in the chat since, so it builds on them
instead of repeating itself. Only the module's own notices to the same
person in the same conversation are shown. The chat's last messages are
dated and include reactions, and a notice with no `Earlier` is told it's
the first about this time: otherwise yesterday's reminder of a repeating
one, 👍'd and done, read as unanswered and today's came out as a nudge.
Prefix and suffix are verbatim: a
marker emoji, how to react. When there's no model, or the call fails,
takes more than 10 s, or answers something unusable (empty, `NO_REPLY`,
too long), the plain `Text` goes out. Each call is an `agent_runs` row of
kind `notice`. Notices sent from a tool, inside a run, leave `Phrase`
empty: the run's own reply is already in the bot's voice.

**Reactions to notices.** Core records each `Notifier` message as a
*notice* (table `notices`: module, conversation, timestamp, person) and
returns its id. A reaction to a notice is passed to that module's
`ReactionHandler` only when:

- the person reacting is the one the notice was for (in a group,
  someone else's 👍 doesn't count);
- the conversation is still bound to a profile that uses the module.

Reactions to anything else never reach a module. Every reaction is still
logged as context for the model, and none starts an agent run, so a
reaction runs code, not the model. Handlers run one at a time, in
arrival order, on a goroutine of their own rather than the receive path,
since one may send a notice and phrasing it takes a model call.
Reminders use this for 👍 done, 😴 snooze and 👎 dismiss; a confirmation
step for risky tools could use the same mechanism.

**Read receipts of notices.** Signal read receipts name only the sent
timestamps, not the conversation. Core looks up the reader's notices
with those timestamps and passes each to the module's `ReadHandler`,
under the same two rules as reactions. Receipts aren't logged and never
start a run. They are optional on Signal and absent on the console, so a
module may use them only to hold something back, never to require
something: reminders don't send a follow-up while the previous message
is unread.

### 6.4 Current modules

| Module | Tools | Jobs | Docs |
|---|---|---|---|
| `people` (always on) | `people.list`, `people.whoami` | – | [modules/people.md](modules/people.md) |
| `memory` | `memory.save` ✎, `memory.update` ✎, `memory.forget` ✎, `memory.list` | `memory.consolidate` | [modules/memory.md](modules/memory.md) |
| `meals` | `meals.status`, `meals.search_recipes`, `meals.get_recipe`, `meals.set_diet` ✎ | `meals.sync` | [modules/meals.md](modules/meals.md), [spec](modules/meals-spec.md) |
| `reminders` | `reminders.add` ✎, `reminders.list`, `reminders.update` ✎, `reminders.snooze` ✎, `reminders.done` ✎, `reminders.cancel` ✎ | `reminders.dispatch` | [modules/reminders.md](modules/reminders.md) |
| `web` | `web.search`, `web.fetch` | – | [modules/web.md](modules/web.md) |

✎ = mutates state.

---

## 7. Agent and tools

One agent loop serves every profile: system prompt + history → model →
tool calls → results → … → answer.

- **The allowlist is enforced in code.** A profile's toolset is built once
  at startup from its patterns (`meals.*`, `people.list`, `*`). A pattern
  that matches nothing fails startup, so a typo can't silently disable a
  tool. The model is shown only the schemas in its toolset. A call to
  anything else, even a tool that exists in another profile, gets
  `error: there is no tool named …` and is never executed.
- **Tools act as the sender.** `agent.Env.Person` is the resolved sender
  of the triggering message. Person-scoped tools (memory, reminders) use it and never
  take a person as an argument, so the model can't act as someone else.
  Tools can also check `Person.Role`; e.g. only adults may change the
  household diet.
- **Failures become tool output.** Errors, panics (recovered) and
  timeouts (60 s per call) are returned to the model as text. A buggy tool
  can't crash the process or end the run.
- **Bounded runs.** `max_steps` model calls per run (default 8). The last
  step offers no tools and tells the model to answer, so a run always ends
  with a reply. Tool output is truncated at 16 KiB.
- **Everything is recorded.** Each run's transcript, model, tokens,
  duration and outcome go to `agent_runs`.

The system prompt has three parts:

1. The profile's own prompt: personality and job.
2. Core context: the profile's house rules (`profiles[].rules`), bot name,
   current time in the household timezone, which conversation this is and
   who is speaking, the household members (role, age, allergies, personal
   diet, notes), the transcript format, and phone chat style. For `auto`
   profiles it adds the `NO_REPLY` rule. When a rule's match woke the bot,
   it says which rule and that `NO_REPLY` is fine if it doesn't apply.
3. A `## <module>` section from each module the profile has tools from:
   the module's `Prompt`, then the `Guidance` of each allowed tool.

The model API is OpenAI-compatible Chat Completions (OpenRouter by
default), or the Responses API with `llm.api: responses`, used
statelessly (`store: false`, the whole conversation every call). A
reasoning model's reasoning (encrypted Responses items, or OpenRouter's
`reasoning_details`) goes back with its turn on the run's later steps and
is kept in the run's transcript. Tool names go on the wire as `module__tool`, because function
names can't contain dots.

---

## 8. Security model

| Threat | Mitigation |
|---|---|
| Something on the host drives the Signal account | No listening port (§4.2). The state dir is `0700`, owned by the `bodi` user |
| SIM swap / re-registration | Registration lock (`setPin`) |
| Strangers using the bot (cost, data) | Only household members are answered (§5.2); unrouted conversations are ignored and not logged |
| Prompt injection (pasted text, recipe content, a confused model) reaching dangerous tools | Per-profile allowlist enforced in code (§7); mutating tools check the sender's role; person-scoped tools use the resolved sender, not model input |
| Unsafe food advice | Safety verdicts are computed by code from labels, allergies, diets and ages; unknown labels fail closed (uncertain, never safe) |
| A bug in one feature taking everything down | Panics in tools, jobs and conversation workers are recovered and logged; signal-cli restarts are supervised |
| Secrets in config or the store | Secrets come only from the environment (`EnvironmentFile`) |

**Known weaknesses:**

- Signal keys and the message history sit **unencrypted at rest** in the
  state directory: signal-cli's SQLite plus bodi's own. Rely on file
  permissions and disk encryption, and back the directory up: losing
  signal-cli's data means re-registering.
- **One process holds every secret** (LLM key, norish key, …).
- **Shared fate:** a hard crash (OOM, a runtime fatal error) stops every
  function at once.

---

## 9. What we gave up, and when to revisit

- **Independent deployment and other languages.** If a feature ever needs
  to live outside the process (another language, another host, someone
  else's code), add a module that forwards a profile's conversations over
  an authenticated API. That would be the router API from §2, built only
  when something needs it. `chat.Transport` and the module contract are
  the seams.
- **presage instead of signal-cli.** Revisit if presage gets tagged
  releases and registration lock, or if the JVM's memory (~200–400 MB)
  becomes a problem. Only `chat/signalcli` would change.
- **Crash-proof message intake.** Closing the §4.2 gap needs a client that
  stores and acknowledges in one transaction. That means embedding the
  protocol (presage), not wrapping signal-cli.

---

## 10. Open questions

- Read receipts: bodi now reads the receipts people send for its
  notices (§6.3). Should bodi also send read receipts for messages it
  handled (`--send-read-receipts`, or per message)?
- Attachments: images reach the model (`GetAttachment`, profile
  `images`); voice messages are transcribed once (`llm.transcribe`). The meals spec's recipe photos (§5.7 there) still need a
  tool that turns a photo into a norish import.
- Polls (`sendPollCreate`, signal-cli ≥ 0.13.23): add to `chat.Transport`
  when the meals planner needs them.
- Message retention: the log grows forever. Add a per-profile retention
  window?
- Typing indicators are sent for every run. Should `auto` profiles skip
  them, since most of their runs end in `NO_REPLY`?
