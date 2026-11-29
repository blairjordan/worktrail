# Engineering guide

## Designing a change

1. Describe the user's observable outcome and how to verify it. Name the clients that need it today.
2. Trace an existing command, its permission checks, persistence, projections, output, and tests. Extend the existing owner when the semantics match.
3. Write down the lifecycle. Cover rejection, duplicate delivery, ambiguous completion, conflict, expiry, restart, and cleanup where applicable.
4. Specify the contract at each boundary. Include identities, ordering, scope, version checks, missing values, and public errors.
5. For a durable design change, record the decision, alternatives, costs, and a test that distinguishes the alternatives. Ask a reviewer to trace an independent client through the same contract when one is available.

## Reviewing boundaries

| Look for | Correction |
| --- | --- |
| A handler checks membership while a second entry point reaches the same state directly | Enforce permission at the shared operation and bind the authorized workspace to each storage query. |
| A UI, hook, or MCP adapter maintains its own task transitions | Route the operation through the existing command owner. |
| A retry appends a second event, or accepts a reused identity with different meaning | Check event identity and matching intent inside the write transaction. |
| A projection changes before an event commits | Commit the append and projection together. Publish notifications after commit. |
| An adapter marks failed work complete | Return an observable error or preserve pending work with its original identity. |
| An event body, bearer token, or setup secret enters diagnostic output | Log operation names, identifiers safe for diagnostics, and error categories. |
| Shared text reaches a shell, template evaluator, or instruction channel | Preserve author and workspace attribution and render escaped text. |
| A package discovers its own runtime configuration | Parse configuration once at startup and pass validated settings to the package that consumes them. |

Identify the affected entry point and invariant when reporting a breach. Repair the owning contract before adding consumers. If a change needs a different invariant, document its scope, consequences, and migration in a decision record.

## Implementation and evidence

Keep SQL in the persistence owner and protocol envelopes in their adapters. Use ordinary Go types for commands and errors. Introduce an interface where a caller needs a genuine alternative implementation. Propagate cancellation and return errors with operation context. Bound input sizes, result pages, and live-client buffers.

Exercise the public workflow against a temporary database and real HTTP handler. Check wrong-workspace and insufficient-permission requests, exact retries, conflicting retries, and concurrent claims. Reopen the database when testing durability. Use an explicit clock or timestamps to test lease expiry. For delivery gaps, reconnect from the last observed sequence and compare the result with the committed log. Keep fixtures synthetic. Report untested paths and distinguish a local protocol test from connecting a released client.
