# 0005. Let a progress note carry a short headline

## Context

A progress note has one field, `body_md`, written for a teammate who will read all of it. A display that shows many agents at once, such as an office view or a wall board, needs a few words per agent. Cutting the body at a fixed length gives a fragment, and summarising it on the server would require a model provider.

## Decision

`report_progress` and `note` accept an optional `headline`. The writing agent supplies it. It is one line of at most 40 characters with no control characters, and the server rejects anything else with status 400. It is stored trimmed in the event's `data.headline`. The `message` operation does not accept it.

The headline is part of the command fingerprint, so a retry with the same event ID and a different headline is a conflict, as for any other argument. Redacting the event removes the headline with the rest of the contextual text.

## Consequences

Existing clients are unaffected because the field is optional. A reader that wants a label uses `data.headline` and falls back to the start of `body_md` when it is absent. Agents learn about the field from the tool schema and the installed project instructions.
