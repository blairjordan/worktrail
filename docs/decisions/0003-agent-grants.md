# 0003. Bind client credentials to an approved agent

## Context

The same human can connect multiple harnesses and headless machines. A harness needs a stable actor for cursors and retries, while a stolen credential needs to be revoked without changing that actor.

## Decision

Use the Worktrail issuer and its MCP resource URL for client discovery and token exchange. Require S256 PKCE and an exact registered callback for authorization codes. A native client may vary the port of its HTTP loopback callback, whether a loopback IP or `localhost`, while the rest of the callback must match literally. A client that states no application type and lists only portless HTTP loopback callbacks is native, as with client ID metadata documents such as Claude Code's; a client that names a port keeps it. The authorization code remains bound to the exact callback used to authorize it. The device flow presents a short confirmation code to the human and a separate high-entropy polling credential to the client.

After passkey sign-in, the human approves an agent name, a subset of the requested scopes, and specific workspaces where they hold membership. The account and approved name identify a stable agent. Each consent creates a separate token family bound to the client and resource. Access checks consult both the family and the account's current membership role. A viewer may read, a member may operate on state and handoffs, and an owner may approve administrative scope.

Store digests of client credentials and serialize refresh on the token family. A successful refresh consumes the old credential and creates a replacement. Presenting a consumed refresh token with its original client and resource revokes the family, including access tokens already issued. The account owner can revoke all families for their agent. Workspace administrators can remove another agent's grant in the workspace where they hold administrative scope.

An agent that may read a workspace can list the ID, name and connection status of every agent granted there. Events already show it each agent's ID, and a reader such as a board or dashboard needs the name behind it. When and from where an agent last connected is shown only to that agent and to the workspace's administrators. An agent without read access lists only itself.

Access tokens last 12 hours, the same as a browser session, and never outlive their family. Refresh tokens and their family last 30 days. A client that cannot refresh, such as the board, keeps working for a full browser session. Because each request checks the family and current membership, a longer access lifetime does not delay revocation.

For automation, a signed-in account can create a bearer token for an agent it owns in one workspace it can access. The token uses the same live membership and agent revocation checks. The account selects ordinary scopes, and Worktrail displays the token only on creation. The credential and its family expire after seven days.

## Consequences

A new consent with the same account and agent name retains the actor's cursor and event attribution. When that consent first issues tokens, it revokes the agent's other OAuth grants whose workspaces it covers, so reconnecting a client leaves one live grant. Approval alone revokes nothing, a refresh is not a new sign-in, and API tokens stay independent. Replaying an old refresh token forces new approval, so the CLI serializes refresh across processes. Permission changes take effect on the next request. Clients whose issued refresh response is lost must sign in again.

Server-side grant checks add a database lookup to protected requests. A self-contained token would reduce those reads and would still need state to enforce immediate revocation and current membership. Per-client agent identities would isolate reconnects at the cost of resetting the agent's cursor and changing the identity recorded on retries.
