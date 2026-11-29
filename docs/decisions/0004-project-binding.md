# 0004. Bind a project to an explicit Worktrail workspace

## Context

A checkout can use an existing Worktrail server and workspace from multiple machines or harnesses. An agent onboarding into a checkout needs a reliable target before it configures its MCP client. The first authenticated read depends on browser approval for that agent.

## Decision

The first `worktrail connect` requires an explicit server origin and workspace slug. The command checks the server’s health and compares its protected MCP resource and OAuth issuer with the supplied origin. It follows no redirects and uses no credentials for these checks.

On success it records version 1 of `.worktrail/project.json`. The file contains the server origin and workspace slug and can be committed with the project. Concurrent connections cannot replace the binding. Later connections reuse it and reject conflicting flags. The command creates the binding before installing harness settings, so interrupted installation can resume using the same target. The harness must be selected explicitly, and lifecycle hooks are opt-in.

The `--check` option validates the target without writing project files. The agent completes sign-in and reads the workspace through the configured harness.

## Consequences

A server outage or inconsistent metadata stops setup before any project files change. An existing harness setting conflict leaves the original setting intact. On repeat connections, the recorded target avoids relying on machine defaults.

The tests exercise both checks and writes, including resuming a partial installation, retaining other MCP entries, rejecting a mismatched issuer and symlinks, and racing two different first connections.
