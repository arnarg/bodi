# memory

Long-term memory: facts and preferences bodi should keep across
conversations. People can say "remember…", the model saves things it's
told in passing, and a nightly job reads the day's chats and tidies up.
It replaces the `notes` module, whose notes are moved over on the first
start.

```yaml
modules:
  memory:
    max_per_person: 200    # person memories per person; default 200
    max_household: 200     # household memories; default 200
    consolidate_model: ""  # a cheap model id; empty turns the nightly job off
    consolidate_at: "03:30" # household time; default 03:30
```

| Tool | Effect |
|---|---|
| `memory.save` ✎ | save a memory: `text`, optional `scope` (`person`, the default, or `household`) |
| `memory.update` ✎ | replace the text of a memory by id |
| `memory.forget` ✎ | delete a memory by id |
| `memory.list` | the memories visible here, with ids, scope, source and dates |

| Job | Schedule |
|---|---|
| `memory.consolidate` | daily at `consolidate_at`, when `consolidate_model` is set: learns from new messages (below) |

## Why no embeddings

The visible memories go into the system prompt in full, as notes did. At
household scale (hundreds of short facts, a few thousand tokens) that
recalls better than retrieval and costs little. So what needed fixing was
how memories get in and how they stay correct, not search. Retrieval
(FTS5, then embeddings) waits until memories outgrow the prompt, or until
past conversations need searching.

## Scopes and who sees what

A memory is either a **person** memory (one person's, private) or a
**household** memory (shared with everyone).

| Memory | Shown when answering | Changed or forgotten by |
|---|---|---|
| person, saved in a direct chat | the owner, in their direct chats | the owner, where it's shown |
| person, saved in a group | the owner, in their direct chats and in that group | the owner, where it's shown |
| household | anyone, in any conversation whose profile uses memory | an adult, or whoever saved it |

The rule behind it: **a memory is never shown in a conversation whose
members haven't already seen it.** A direct chat is only ever the owner's
own (design §6.3). A person memory from a group was said in front of that
group. So something told to bodi in private can't come up in the family
group, even when that person is the one bodi is answering there. The
cost: in a group, bodi doesn't know what a person told it in private. The
module's prompt section says so, so the model asks rather than claiming
not to know.

- Household memories are for facts meant for everyone: the plumber's
  number, "we're at grandma's every other Sunday", or things said openly
  in the household group.
- Tools act on `env.Person` and the current conversation, as notes did.
  There is no person argument, and an id that isn't visible here is
  answered as if it didn't exist. Strangers get an error.
- Children can save household memories but can only change or forget the
  ones they saved, so the plumber's number survives a five-year-old.
- Like notes, a person's memories belong to the person, not the profile.
  Any profile that allows the memory tools uses them. `profile` and
  `conversation_id` record where each one came from.

## Saving in conversation

The module's prompt section lists the visible memories (household first,
then the speaker's), each with its id, date and `(inferred)` if the
nightly job wrote it. It tells the model to:

- save lasting facts and preferences without being asked (likes and
  dislikes, routines, people, dates, health and diet) and say so in a
  word. Small talk and one-off requests aren't saved;
- `memory.update` a memory that changed rather than save a second one;
- `memory.forget` when asked, or when a memory is wrong;
- use household scope only for facts meant for everyone;
- trust `(inferred)` memories less, and check before relying on one for
  anything that matters.

An update made with a tool marks the memory `explicit`: someone confirmed
it.

## Nightly consolidation

`memory.consolidate` reads each conversation's messages since it last ran
and asks `consolidate_model` for changes to the memories it may touch.
This catches what the chat model didn't save, folds duplicates together,
and corrects facts that changed. It runs at night, so replies never wait
for it.

**Which conversations.** Those whose latest logged message belongs to a
profile that allows a `memory.*` tool. Others are never read.

**What it may change** is fixed by the kind of conversation, not chosen
by the model:

| Conversation | New memories are | It may update | For reference only |
|---|---|---|---|
| direct chat with P | P's person memories | P's person memories | household memories |
| group | household memories | household memories | person memories saved in that group |

So a private chat never produces or changes a household memory, and a
group never changes anyone's private memories.

**One model call per batch.** It gets the household members, the
memories it may change (with ids, `(inferred)` marked), the reference
memories, and up to 200 new messages as `[date time] Name: text` (bodi's
own lines as `bodi: …`, photos as `[photo]`, voice messages as their
transcript). It answers in strict JSON:

```json
{"operations": [
  {"op": "add",    "id": 0,  "text": "Arnar dislikes mushrooms"},
  {"op": "update", "id": 12, "text": "Arnar works at Marel since December 2026"},
  {"op": "delete", "id": 15, "text": ""}
]}
```

Code checks every operation before applying it:

- `update` and `delete` must name a memory from the list it may change;
  others are dropped.
- **Only inferred memories can be deleted.** Something a person asked bodi
  to remember is never silently dropped; the job can only update it.
- An updated memory becomes `inferred`: its text is now the job's
  wording.
- `add` is dropped when the text is empty, over 2000 characters, or
  repeats an existing memory in scope (case-insensitive), or when the
  scope is full. A full scope is logged, not an error.
- At most 50 operations per batch.

The operations and the conversation's cursor (last message id read) are
written in one transaction, so a failed model call leaves the batch to
be read again on the next run. A conversation's first run starts from
the beginning of its log (so existing chats are learned from) and reads
at most 10 batches per night; the rest wait for the next night. Each call
is recorded in `agent_runs` as kind `memory.consolidate`, with the
conversation and the full transcript.

The instructions also say not to store small talk, things only bodi
said, reminders (kept elsewhere), guesses, anything someone asked to
forget or not remember, or secrets like passwords, PINs and card numbers.
A person can still save those on purpose with `memory.save`.

`bodi job memory.consolidate` runs it immediately. `bodi check` reports
whether it's enabled.

## Storage

- Table `memories` (migrations tracked in `goose_memory`): `scope`
  (`person | household`), `person_id` (the owner; NULL for household),
  `body`, `source` (`explicit | inferred`), `saved_by` (who saved it with
  a tool; NULL when inferred), `conversation_id` and `profile` (where it
  was saved or learned), `created_at`, `updated_at`. Forgetting deletes
  the row.
- Table `memory_cursors`: per `(transport, conversation_id)`, the last
  message id the job has read.
- The message log stays in core. The job reads it through
  `store.Conversations` and `store.MessagesAfter`.

## Moving from notes

The first migration copies every row of `notes` into `memories` as an
explicit person memory, keeping its id, owner, text, profile and date,
and then drops `notes` and `goose_notes`. It runs once in one
transaction. On a database that never had notes it copies nothing.

Imported notes have no conversation recorded, so they are shown only in
the owner's direct chats. That's where notes were used: the assistant
profile.

A config that still has `modules.notes` fails at startup with a message
saying it is now `modules.memory`. A `notes.*` tool pattern fails as any
pattern that matches nothing does.

## Later

- `memory.search_history`: FTS5 over the message log, limited to
  conversations the speaker is in, for "what did we decide last week?".
  Use the `trigram` tokenizer, since `unicode61` doesn't stem Icelandic.
- Embeddings when memories outgrow the prompt: float32 BLOBs in SQLite,
  brute-force cosine in Go, combined with FTS5.
- A digest after consolidation ("I picked up 3 things yesterday: …") so
  inferred memories get seen and corrected. It could go out through
  `Notify`, with 👎 to drop one.
