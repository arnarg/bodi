# notes

Per-person memory: things a household member asks the bot to remember.

```yaml
modules:
  notes:
    max_per_person: 200 # default
```

| Tool | Effect |
|---|---|
| `notes.remember` ✎ | save a note (1–2000 chars) for the person being answered |
| `notes.list` | their notes with ids and dates |
| `notes.forget` ✎ | delete one of their notes by id |

- **Scoped to the sender.** Every tool acts on `env.Person`, the resolved
  sender. There is no person argument, so a model can't read or write
  someone else's notes. Strangers get an error.
- **Owned by the person, not the profile.** Any profile that allows the
  notes tools sees the speaker's notes. The `profile` column records where
  each note was saved.
- **Prompt context.** For profiles with notes tools, the speaker's notes
  are listed in the system prompt, so recalling them needs no tool call.
- Table `notes` (migrations tracked in `goose_notes`).
