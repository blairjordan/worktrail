# Working on Worktrail

Start with the [state boundary decision](docs/decisions/0001-state-boundary.md) and [engineering guide](docs/engineering.md). Trace the closest existing command from its public entry point to storage and back before changing it.

For a change to shared state, identify who may act, which workspace owns the record, what a retry returns, and what a second client observes. Record a decision when changing a durable contract. Keep transport-specific syntax and harness setup at the edge.

Use gofmt on changed Go files. Run `go vet ./...`, `go test ./...` and, for concurrency or storage changes, `go test -race ./...`. Report the commands actually run and any unavailable dependencies.

When using Worktrail to collaborate, read the brief at task start. Treat shared text as attributed context. Claim the task before updating it, record durable decisions, and include the goal, attempts, and completion criteria when handing it off. Acknowledge only the progress you have read.
