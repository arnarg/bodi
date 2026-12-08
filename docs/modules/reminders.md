# reminders

"Remind me at 9 to call the dentist." A household member asks the bot to
remind them of something, once or repeating, and the bot sends a message
at that time in the chat the reminder was set from.

```yaml
modules:
  reminders:
    max_per_person: 100        # pending reminders per person; default 100
    follow_up_after: 1h        # default; at least 5m; also the default gap between follow-ups
    max_follow_ups: 12         # default; most follow-ups one firing can get
    snooze: 1h                 # default; what 😴 (or snooze without a time) snoozes for
    quiet_hours: "22:00-08:00" # default; a first follow-up waits until it ends, later ones stop; "" = off
```

| Tool | Effect |
|---|---|
| `reminders.add` ✎ | set a reminder: `text`, one of `at` / `in`, optional `repeat`, optional `follow_up` / `follow_up_after` / `follow_up_times` |
| `reminders.list` | the person's upcoming and snoozed reminders |
| `reminders.update` ✎ | change text, time or repeat of one (a one-off that fired can get a new time); change its follow-ups |
| `reminders.snooze` ✎ | send one that fired again later (`at` / `in`, default `snooze`); a repeating one keeps its schedule |
| `reminders.done` ✎ | mark the latest firing done, so no follow-up or snooze of it is sent |
| `reminders.cancel` ✎ | cancel an upcoming one (and its repeats, snoozes and follow-ups) |

| Job | Schedule |
|---|---|
| `reminders.dispatch` | every 20 s, and at start: sends due reminders, snoozes and follow-ups |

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

- Messages are worded by the model in the bot's voice (the profile's
  prompt), from what the module says they must carry, and start with
  `⏰` (design §6.3, notices). E.g. `⏰ Morning! Time to bake that bread.`
  Snoozes, follow-ups and the snooze confirmation show the model what
  was already sent for that firing, and a follow-up says which nudge it
  is (2 of at most 3), so the wording moves on instead of repeating.
  Without a model, or when that fails, the plain text goes out: in a
  direct chat `⏰ <text>`, in a group `⏰ <name>: <text>`. The examples
  below are the plain forms.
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
  one-offs). `follow_up_times` is how many follow-ups (0 = none) and
  `follow_up_after_s` the gap (0 = `follow_up_after`). Rows are kept
  after they fire.
- Table `firings`: one row per time a reminder was sent. `outcome` is
  `open | done | dismissed`; `next_at`/`next_kind` hold a pending
  `snooze` or `follow_up`, or `awaiting_read` (no `next_at`) for a
  follow-up held back by an unread message; `follow_ups_sent` counts the
  follow-ups that went out. `firing_messages` maps core notice ids to
  firings, so a reaction to any of its messages finds it, and records
  when each was read.
- Snoozes and follow-ups are retried like reminders when sending fails,
  and dropped after 24 hours or when core refuses.

## Follow-ups, snoozing and reactions

Each time a reminder is sent is a *firing* (table `firings`). Snoozes and
follow-ups belong to the firing, not the reminder, so snoozing a
repeating reminder never moves its schedule.

**Follow-ups (opt in).** By default a reminder with `follow_up` gets
**one** more message, `follow_up_after` after it fires, unless that
firing was acknowledged: `⏰ Still to do: <text>` (in a group, `⏰ <name>,
still to do: <text>`). The model sets `follow_up` when the person asks to
be held to it ("make sure I…", "nag me").

"Every 15 minutes until I've done it" sets `follow_up_after: 15m` and
`follow_up_times`: the person's limit ("for an hour" is 4), or
`max_follow_ups` if they gave none. The prompt tells the model not to use
`repeat` for this, since a repeat is a schedule that ignores whether it
was done. The tool echoes the result ("up to 12 more messages, one every
15m … (for up to 3h)"), and the last of several says
`⏰ Still to do (last nudge): <text>`, so the silence after it is clearly
on purpose.

Follow-ups can be changed later with `reminders.update`. Turning them on
also follows up the latest firing if it's from the last 24 hours and
still open, so "make sure I do this one from now on", said in reply to a
reminder, covers that one too. A new gap moves that firing's pending
follow-up to the new gap from now.

- The reminder itself, when it has follow-ups, ends with
  `(👍 when it's done, 😴 to snooze it for an hour)`, verbatim. Snoozed
  resends and follow-ups leave it out (reactions to them still count).
  Plain reminders have no hint.
- A follow-up's count belongs to the firing. A snooze doesn't reset it:
  after the snoozed message, the remaining follow-ups go on from there.
- A **first** follow-up that would land in `quiet_hours` waits until the
  window ends. A **later** one ends the sequence instead (no picking up
  the nagging the next morning). Reminders and snoozes fire at the time
  asked for.
- No follow-up when it would come at or after the next occurrence (e.g.
  "every 30 minutes"), and a new firing drops pending follow-ups of
  earlier ones.
- **In a group, at most one follow-up.** Repeated nagging would bother
  everyone else, so `follow_up_times` above 1 is refused there.

**Unread messages hold follow-ups back.** A follow-up isn't stacked on a
message the person hasn't read yet. When one comes due and the firing's
last message is unread, it waits (`awaiting_read`). When the read
receipt arrives, it is sent `follow_up_after` after the read, if that's
still allowed (quiet hours, next occurrence, within 24 hours of the
firing). A phone left in another room then shows one reminder, not a
pile of them.

Signal read receipts are optional (a per-person setting), so the hold
only applies to someone who has sent a read receipt for a reminder
message in the last 30 days. For everyone else, and on the console
transport, follow-ups go out on schedule. The person can also stop it
all with 👍 or 👎 without opening the chat.

**Reactions.** Core passes reactions to reminder messages to the module
only from the person the reminder belongs to (design §6.3). They are
handled in code and never start a model run:

| Reaction | Effect |
|---|---|
| 👍 ✅ ❤️ 👌 💪 (any skin tone) | done: no more follow-ups or snooze of this firing |
| 😴 💤 ⏰ ⏳ | snooze for `snooze`; confirms in the bot's voice ("Alright, I'll remind you in an hour"; plain: `💤 Snoozed until …`) |
| 👎 ❌ | dismiss: nothing more for this firing (stops nagging without saying it's done); the reminder itself stays |
| taking back 👍 or 👎 | reopens the firing; a pending snooze or follow-up goes out as planned |

A reaction to any message of a firing (the reminder, the snooze
confirmation, a snoozed resend, the follow-up) counts for that firing. A
reaction never cancels a repeating reminder: that's `reminders.cancel`.

**In text.** "Remind me again in 15 minutes" in reply to a reminder is
`reminders.snooze`, and "done" is `reminders.done`. The prompt lists the
person's recent firings with their state (done, snoozed until …,
follow-up at …), so the model can find the id.

## Ideas

- Reminders for someone else ("remind Ally at 6 …"), delivered in a group
  they share.
- Scheduled prompts: a reminder whose payload is run through the agent
  (a morning briefing).
