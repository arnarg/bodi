<img src="assets/icon.svg" width="64" height="64" alt="">

# bodi

A household chat bot on Signal. It is one bot account with different
behaviour per conversation: a meal planner in the family group, a
personal assistant in direct chats, and whatever modules you add next.
Icelandic *boði*: messenger.

- **Profiles** bind conversations (`group:<id>`, `dm:<name>`, `dm:*`) to a
  prompt, a model, a reply policy and a tool allowlist.
- **Modules** (`people`, `memory`, `meals`, `reminders`, `web`) contribute tools, jobs and
  prompt context, and own their tables.
- **signal-cli** runs as a supervised child process over stdio JSON-RPC,
  so nothing listens on a port.

Design: [`docs/design.md`](docs/design.md). Implementation:
[`docs/implementation.md`](docs/implementation.md). Progress:
[`docs/progress.md`](docs/progress.md).

## Development

```sh
nix develop                        # go, gomod2nix, signal-cli
cp bodi.example.yaml bodi.yaml
export BODI_LLM_API_KEY=…          # OpenRouter key; set llm.model in bodi.yaml
export BODI_NORISH_API_KEY=…       # optional: meals module's norish sync
export BODI_JINA_API_KEY=…         # optional: web.search; web.fetch also works keyless

go run ./cmd/bodi tools            # profiles, routing, allowed tools
go run ./cmd/bodi check            # LLM config, modules, norish, signal-cli
go run ./cmd/bodi                  # chat in the terminal (console transport); logs in data/bodi.log
go test ./...
```

Console commands:

- `/as <name>`: switch speaker
- `/group [<id>]`: list or switch groups
- `/dm`: toggle a direct chat
- `/reply <n> <text>`: quote-reply to message *n*
- `/react <n> <emoji>`: react to message *n*
- `/attach <path> [caption]`: send a file (images are shown to the model; voice messages (.aac, .m4a, .mp3, …) are transcribed when `llm.transcribe.model` is set)

`@bodi` addresses the bot in a group (so do a voice message starting with
its name and, when the profile sets `trigger_reaction`, `/react <n> 🤖`),
and `ping` works without a model.

- After changing a migration or a `query.sql`, run `go tool sqlc generate`
  (the generated code is committed).
- After changing Go dependencies, run `gomod2nix generate`.

## Deployment (NixOS)

See [`docs/implementation.md`](docs/implementation.md#deployment-nixos) and
the comment at the top of [`nix/module.nix`](nix/module.nix) for
registering the bot number.
