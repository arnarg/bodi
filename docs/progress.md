# Progress

## 2026-11-20: core and first modules ✅

| Item | Status | Notes |
|---|---|---|
| Repo, Go module `github.com/arnarg/bodi`, flake, gomod2nix, NixOS module | ✅ | `nix build .#bodi` works; module evaluated in a throwaway system; binary loads the generated config |
| Core store and migrations (persons, settings, messages, agent runs, sync state) | ✅ | goose version table per migration set |
| Config: profiles, selectors, module sections, validation | ✅ | |
| `chat/signalcli`: supervised `signal-cli jsonRpc` over stdio | ✅ | Tested against a fake signal-cli (the test binary). The real signal-cli 0.14.9 was checked for argv/flags, `version`, out-of-order responses, and the restart loop on an unregistered account. **Not yet run against a registered number.** |
| `chat/console`: several groups, DMs, speakers | ✅ | |
| Profile routing, reply policies, stranger handling | ✅ | |
| Per-conversation workers, batching, history bounded by log id | ✅ | |
| Agent loop with allowlisted toolsets | ✅ | Not yet run against a real model (needs a key). The OpenAI adapter is mealer's, unchanged. |
| Scheduler | ✅ | |
| `people`, `notes` modules | ✅ | |
| `meals` module: mealer's norish client, mirror, labelling; tools; safety verdict; sync job | ✅ | Live norish not yet verified from bodi (mealer's own check was never run against it either) |
| `bodi check`, `tools`, `job`, `signal-cli` commands | ✅ | |
| Docs | ✅ | |

## 2026-12-06: reminders ✅

| Item | Status | Notes |
|---|---|---|
| `module.Notifier` / `Bot.Notify`: post to one person's conversation, checked by core | ✅ | Bound to a profile using the module, and the person has written there |
| `reminders` module: add, list, update (snooze), cancel; `reminders.dispatch` every 20 s | ✅ | One-off and repeating (minutes … years, weekdays); DST and month-end handled; late catch-up sends once |
| Tried against a real model and Signal | ⏳ | Watch whether the model's `at` times are right; the tool echoes them back |

## 2026-12-06: reactions and reminder follow-ups ✅

| Item | Status | Notes |
|---|---|---|
| Core `notices` and `module.ReactionHandler`: reactions to a module's `Notify` messages go back to that module | ✅ | Only from the person the notice was for, and only while the profile uses the module; never starts a run |
| Reminder firings: opt-in follow-up (once, quiet hours), 👍/😴/👎 reactions, `reminders.snooze`, `reminders.done`, `follow_up` on `add`/`update` | ✅ | Snoozing a repeating reminder doesn't move its schedule |
| Reactions against real Signal envelopes | ⏳ | Matching uses the sent timestamp (`targetSentTimestamp`); check emoji variants from phones (skin tones, ❤️ with and without U+FE0F are handled) |
| `TestEndToEndConsole` is flaky under `go test ./...` | ⏳ | Already on main: the two DM messages are sometimes batched into one run (by design, §5.4), and the script only answers the newest |

## 2026-12-06: repeated follow-ups and read receipts ✅

| Item | Status | Notes |
|---|---|---|
| Reminders: `follow_up_after` / `follow_up_times` per reminder, capped by `max_follow_ups`; the last says "last nudge" | ✅ | The default single follow-up is `times: 1`; groups get at most one; a later follow-up in quiet hours ends the sequence; a snooze doesn't reset the count |
| Signal read receipts → `module.ReadHandler` for notices | ✅ | Matched by sent timestamp and person, then the same rules as reactions |
| Reminders hold a follow-up while the last message is unread, and send it `follow_up_after` after the read | ✅ | Only for people who sent a read receipt for a reminder message in the last 30 days |
| Read receipts against real Signal envelopes | ⏳ | Check that `receiptMessage.timestamps` match the sent timestamps of notices, in DMs and groups |
| Does the model use `follow_up_times` and not `repeat` for "every 15 minutes until I've done it"? | ⏳ | |

## 2026-12-06: images ✅

| Item | Status | Notes |
|---|---|---|
| `chat.Transport.GetAttachment` (signal-cli `getAttachment`; console `/attach <path>`) | ✅ | Tested against the fake signal-cli; response shape (`{"data": base64}`) checked in the 0.14.9 jar |
| `llm.Message.Images` → OpenAI content parts (`data:` URLs) | ✅ | |
| History attaches the newest `images` (profile, default 4) images; the rest and other files are described in `[brackets]` | ✅ | Images are re-fetched every run and never stored in `agent_runs` |
| Tried against a real vision model and Signal | ⏳ | A model without image input makes runs fail: set `images: 0` on its profile |

## 2026-12-06: voice messages ✅

| Item | Status | Notes |
|---|---|---|
| `llm.Transcriber`: `POST /audio/transcriptions` with base64 JSON (`input_audio`) | ✅ | Transcription models only (Voxtral, Whisper, …), not chat models with audio input: chat completions no longer carry audio. OpenAI's own endpoint wants multipart; OpenRouter takes JSON. Providers time out after 60 s of processing |
| Voice messages transcribed once by `llm.transcribe.model`; transcript kept in `attachments_json` | ✅ | Recorded as `transcribe` agent runs; failures are retried next run; 8 MB cap. Quotes of a voice message quote its transcript |
| Console `/attach` knows audio extensions | ✅ | Go's built-in MIME table has none |
| Transcription on its own API: `llm.transcribe.base_url` and `api_key_env` (default: the chat API and key) | ✅ | For chat APIs without transcription models, e.g. Command Code; `bodi check` reports the transcription model and URL |
| API errors carry the provider's reason | ✅ | The SDK's error text is only "400 Bad Request"; `llm` appends the provider's message, so `agent_runs.error` and logs say why |
| Tried against a real audio model and Signal voice notes | ⏳ | Check the content type Signal Android/iOS voice notes arrive with (expected `audio/aac`) |

## 2026-12-07: memory ✅

| Item | Status | Notes |
|---|---|---|
| `memory` module replaces `notes`: person and household scopes, `save` / `update` / `forget` / `list` | ✅ | A memory is never shown in a conversation that hasn't already seen it: person memories only in the owner's direct chats and the group they were saved in |
| Notes moved over by the first migration | ✅ | Ids, owner, text, profile and date kept; `notes` and `goose_notes` dropped. `modules.notes` in a config fails startup with a pointer to `modules.memory` |
| The model saves lasting facts unasked and updates instead of duplicating | ⏳ | Prompt guidance only; watch with a real model that it saves the right things and doesn't save chatter |
| `memory.consolidate` nightly job: per-conversation cursor, strict-JSON operations checked in code | ✅ | Direct chats only touch the owner's memories, groups only household ones; only inferred memories can be deleted |
| Consolidation against a real model | ⏳ | Set `consolidate_model`; check the first backfill (every existing chat, ≤ 2000 messages per conversation per night) in `agent_runs` |

## 2026-12-07: addressing the bot without typing ✅

| Item | Status | Notes |
|---|---|---|
| Voice messages transcribed when they arrive, in every bound conversation | ✅ | Before, only those a run's history happened to include were, so the nightly memory job saw the rest as `[file]`. Strangers' voice messages too (context only) |
| A group voice message that calls the bot by name in its first three words is addressed; `bot_aliases` for other spellings | ✅ | Case and accents folded (`Bóði` → `bodi`) |
| `trigger_reaction` per profile: reacting with it (e.g. 🤖) to a message has the bot answer that message | ✅ | On behalf of its author; quoted in the reply; pinned into the history when older than the window; not answered twice (checked against `agent_runs.trigger`) |
| How Voxtral spells "Boði" in Icelandic and English voice notes | ⏳ | Check `transcribe` runs in `agent_runs` and add what it writes to `bot_aliases` |

## 2026-12-07: rules ✅

| Item | Status | Notes |
|---|---|---|
| `rules` module: `add`, `list`, `set_limit`, `remove`; per conversation; `rules.expire` hourly | ✅ | A new rule waits for its author's 👍 on a confirmation notice (👎 drops it, 24 h to answer); `confirm: false` skips that. Adults only by default; only adults can match everyone's messages |
| Matchers (`from`, `link_hosts`, `attachment`, `keywords`, `regex`) wake the bot in `addressed` groups through `module.Triggerer` | ✅ | `internal/rulematch`; a new matcher is tried on the last 30 days and refused when too broad; refused in direct chats |
| Per-rule limit: `per_hour` from config or chat, capped by `max_per_hour` | ✅ | Sliding hour, in memory |
| `profiles[].rules`: house rules from config, with optional matchers, rendered at the top of Context | ✅ | Unknown keys in a rule fail startup |
| `agent.Tool.Guidance`: how-to lines shown only to profiles that allow the tool; memory's moved there | ✅ | |
| `/react` on the console confirming a rule; a real model using `rules.add` only when asked and staying quiet on false matches | ⏳ | |

## 2026-12-07: local transcription ✅

| Item | Status | Notes |
|---|---|---|
| `llm.transcribe.upload: multipart` (default `json`) | ✅ | The SDK's `audio.transcriptions` call: a `file` part named `voice.<format>`, `model`, `response_format=json`. For OpenAI, CrispASR, whisper.cpp, LocalAI. `duration` is read when `usage.seconds` is missing |
| No key needed for a transcription API of its own | ✅ | With `llm.transcribe.base_url` set and its key variable empty, no Authorization header is sent; `bodi check` says "no API key". Through the chat API a missing key still disables transcription |
| Tried against CrispASR with a Signal voice note (`audio/aac`) | ⏳ | Its built-in decoders may not read raw AAC on Linux; if not, transcode (ffmpeg) before upload |

## 2026-12-08: notices in the bot's voice ✅

| Item | Status | Notes |
|---|---|---|
| `module.Notice`: plain `Text`, and a `Phrase` core words in the profile's voice (`llm.notice_model`), with verbatim `Prefix`/`Suffix` | ✅ | Falls back to `Text` without a model, on errors, after 10 s, or for an empty/`NO_REPLY`/over-long answer. Logged as `agent_runs` kind `notice` |
| Reminders: the reminder, snoozed resend, follow-ups and the 😴 confirmation are phrased; the reaction hint is only on the reminder itself | ✅ | Hint reads `(👍 when it's done, 😴 to snooze it for an hour)` |
| `Notice.Earlier`: the model sees what a reminder's earlier messages said, however much chat came between; follow-ups say which nudge they are | ✅ | Only the module's own notices to the same person in the same conversation; the newest 15 |
| Reaction and read receipt handlers run on their own goroutine, in order | ✅ | A phrased snooze confirmation no longer holds up receiving |
| Phrasing against a real model | ⏳ | Check it keeps the reminder's wording and times, and the chat's language |
| A firing whose follow-ups were turned on after it went off never shows the hint | ⏳ | The next firing has it; acceptable? |

## 2026-12-18: Responses API ✅

| Item | Status | Notes |
|---|---|---|
| `llm.api: chat_completions \| responses` (default `chat_completions`) | ✅ | One switch for every chat model (profiles, notices, memory consolidation, meals classification); transcription keeps its own endpoint. `bodi check` shows the API and URL |
| Responses used statelessly | ✅ | `store: false` and the whole conversation each call; assistant text and tool calls become separate `message`/`function_call` items, tool results `function_call_output`. Function tools sent with `strict: false`. An empty or `incomplete` answer is `ErrEmptyResponse` with the reason |
| Reasoning carried between tool steps and kept in `agent_runs` transcripts | ✅ | `llm.Message.Reasoning`: Responses reasoning items (`include: reasoning.encrypted_content`) or OpenRouter's Chat Completions `reasoning_details`, sent back verbatim on the following steps of the run, only to the API that produced them. `Text` (summary or reasoning text) is for transcripts only. Not carried into later runs: the history is rebuilt from the message log |
| Tried against a real Responses endpoint (OpenAI, OpenRouter) | ⏳ | |

## Next

1. **Go live on Signal.** Register the bot number, set the PIN, add the
   bot to the family group, and bind it. Confirm mentions, quotes and
   reactions against real envelopes.
2. **Talk to a real model** in console mode with a key. Tune
   `prompts/*.md` and the core context.
3. **Meals planner, phase 1 of the spec:** slot templates, weekly plan
   proposal, commit to norish, groceries. These become new `meals.*` tools
   and jobs, with the weekly message sent through `Poster`.
4. Transport additions as features need them: polls.
   Recipe photos → norish import (meals spec §5.7) now only needs a tool.
5. Retention for `messages` and `agent_runs`.
6. Retire the standalone `mealer` repo once the meals module covers it.
