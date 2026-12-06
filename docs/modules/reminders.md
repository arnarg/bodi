# reminders

"Remind me at 9 to call the dentist." A household member asks the bot to
remind them of something, once or repeating, and the bot sends a message
at that time in the chat the reminder was set from.

```yaml
modules:
  reminders:
    max_per_person: 100 # pending reminders per person; default 100
```

| Tool | Effect |
|---|---|
| `reminders.add` ✎ | set a reminder: `text`, one of `at` / `in`, optional `repeat` |
| `reminders.list` | the person's upcoming reminders |
| `reminders.update` ✎ | change text, time or repeat of one; also snoozes one that already fired |
| `reminders.cancel` ✎ | cancel an upcoming one (and its repeats) |

| Job | Schedule |
|---|---|
| `reminders.dispatch` | every 20 s, and at start: sends what is due |

## Times

The model turns whatever the person said into structured arguments; Go
never parses natural language. The core context already gives the model
the current time and timezone.

- `at`: a local date and time, `YYYY-MM-DDTHH:MM`, in the household
  timezone (an RFC 3339 time with an offset also works). A date without a
  time is refused, so the model has to pick one.
- `in`: a duration from now: `20m`, `1h30m`, `2d`, `1w`, `90 minutes`. It
  saves the model from doing date arithmetic for relative requests.
- `repeat`: `{"unit": minute|hour|day|week|month|year, "interval": N,
  "weekdays": [mon … sun]}`. Weekdays only go with `unit: week`. The
  minimum is every 5 minutes.

The tool answers with the time it understood, both absolutely and
relatively ("at Mon 7 Dec 2026 09:00 (in 18 hours 57 minutes), repeating
every week on Mon"). The prompt tells the model to repeat that to the
person, so a misunderstanding is visible immediately. The module's prompt
section also gives defaults for vague times (morning 09:00, evening 18:00,
…).

A one-off time more than a minute in the past is refused. A repeating
reminder may start in the past ("every day at 07:30", said in the
afternoon, given as today 07:30); it first fires at the next occurrence.
With `weekdays`, the first one is on the first matching day.

## Recurrence

Occurrences are counted from the first one (the *anchor*) in the household
timezone:

- days, weeks and weekdays keep their wall-clock time across DST changes;
- months and years keep the anchor's day of month, using the last day of
  shorter months (the 31st → 28 Feb → 31 Mar; 29 Feb → 28 Feb);
- every N weeks counts from the anchor's week (weeks start on Monday);
- minutes and hours are fixed durations.

## Delivery

Reminders fire through `deps.Notify` (design §6.3). Core only delivers to a
conversation that is bound to a profile allowing a `reminders.*` tool and
where the person has written before, so a direct-chat reminder can only go
to that person's own chat. The conversation id is taken from `agent.Env`,
never from model input.

- In a direct chat the message is `⏰ <text>`. In a group it is
  `⏰ <name>: <text>`.
- The message goes into the message log like any bot reply, so the model
  sees it as context when the person answers "snooze 10 min". The prompt
  also lists reminders fired in the last 24 hours with their ids.
- If bodi was down when a reminder was due, it is sent once on startup
  with `(late: this was due …)`. A repeating reminder then moves to its
  next occurrence after now, so a long outage doesn't cause a burst of
  messages.
- When sending fails (signal-cli down), it is retried on every run for up
  to 24 hours, then marked `failed`. When core refuses
  (`module.ErrNotAllowed`, e.g. the profile no longer allows reminders),
  it is marked `failed` at once.
- Firing is at-least-once: a crash between sending and marking can repeat
  a reminder after restart.

## Scope and storage

- **Scoped to the sender.** Every tool acts on `env.Person`. Nobody can
  list, change or cancel someone else's reminders, and strangers get an
  error.
- Table `reminders` (migrations tracked in `goose_reminders`). `status` is
  `pending | done | cancelled | failed`; `due_at` is the next firing (UTC),
  `anchor_at` the first occurrence, and `repeat_json` the rule ('' for
  one-offs). Rows are kept after they fire.

## Ideas

- Mark done with a 👍 reaction, and re-nag after a while if there's none.
- Reminders for someone else ("remind Ally at 6 …"), delivered in a group
  they share.
- Scheduled prompts: a reminder whose payload is run through the agent
  (a morning briefing).
