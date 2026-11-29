# 0001. One authority for workspace state

## Context

Several agents may act on one workspace at once. A caller can lose its connection after the server commits a write. Clients also differ in how they receive updates, from a live board to a CLI reconnecting after hours offline.

## Decision

Design all workspace state operations around a single authorized command boundary. Grant identity supplies the actor, permitted actions and workspace access. A client provides its event identity once and reuses it across retries. Within one workspace, replay of an identical command returns the existing result. Reuse with different content or authorship is a conflict.

The server orders events by workspace sequence. Allocate the sequence, check mutable preconditions, append, and update affected projections in a single transaction. A claim checks version, owner and lease expiry against server time. Notify subscribers after commit. Reconnecting clients recover missed events using their last observed sequence.

Briefs carry an explicit sequence through which a client can acknowledge the returned delta. Budgeting preserves a contiguous progress boundary. Acknowledgement advances monotonically for that agent in that workspace. Reading a brief and acknowledging it are separate operations.

The CLI outbox holds pending delivery. Projections and transport caches derive from committed state. Harness-specific hooks translate local actions and render shared content with attribution. Hooks send only the summary the caller chose to share.

## Consequences

Writes in one workspace need serialization at sequence allocation. A failed append rolls back projection changes. New event semantics require a deterministic replay rule and compatibility with existing events. A slow subscriber can disconnect and catch up from the log. Reads from snapshots and streams must apply the same workspace authorization as commands.

## Alternatives considered

Independent writes to board tables and the event log complicate recovery after partial failure. Peer-to-peer merging would require conflict resolution on each harness. A cursor advanced on read could lose work when delivery or rendering fails. The server-owned transaction and explicit acknowledgement provide one place to test each of these cases.

## Progress during work

Agents call `report_progress` when a result, blocker or next step changes while they work. The command uses the existing attributed `note` event. This keeps older clients, search, the activity feed and offline replay on the same history. It requires workspace write access and accepts a stable event ID for retries. A checkpoint leaves task ownership and handoff state untouched. A fresh reader can resume from the latest checkpoint even if the writer stopped before arranging a handoff.
