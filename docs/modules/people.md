# people

Always enabled; no config. It exposes core's household registry
(`persons`, seeded from `household.members`) to the model as read-only
tools.

| Tool | Returns |
|---|---|
| `people.list` | everyone: name, role, age, allergies, personal diet, notes, whether they have a chat account |
| `people.whoami` | the person being answered (`env.Person`), or "not a household member" |

The members are also listed in every system prompt (core context), so
these tools are mostly for profiles that want structured data.

Persons are edited in config, not from chat (yet). Config wins on every
start: members are matched by name, and their fields are overwritten.
