# 0002. Passkey enrollment and browser sessions

## Context

The first owner needs a way to set up a self-hosted server without an email provider. A signed-in owner must also be able to invite a teammate without issuing them an agent token. Browser requests need their own credentials for reviewing and approving agent access.

## Decision

On startup, the server issues a private enrollment link while owner enrollment is pending. The link expires after 24 hours. Restarting replaces that link while preserving the pending owner ID. One-time team invitations also expire after 24 hours. The server owner may issue an invitation only for a team workspace they own. The recipient enrolls as a member of that workspace.

The enrollment secret is in the URL fragment. The page removes it from the address bar and submits it in the body of a same-origin request. Storage contains only the secret hash. A registration or login challenge lasts five minutes and belongs to the browser presenting the matching HttpOnly flow cookie. The server consumes that challenge before verifying the authenticator response.

Passkeys require user verification and a discoverable credential. The server verifies the challenge, relying-party ID, origin, and authenticator response with its WebAuthn library. Use a stable HTTPS hostname in production. Local development can use HTTP on localhost.

Enrollment provisions workspace membership for the pending user ID after a valid passkey response. Provisioning accepts retries for the same ID. A database transaction consumes the invitation or setup link, saves the passkey and user, and creates the browser session. If the server stops after provisioning and before that transaction commits, the pending user cannot authenticate and can try again with the same ID.

Browser sessions last 12 hours. Storage holds a hash of the session cookie value. Sign-in creates a new session, and sign-out deletes the session on the server. Browser mutations require the configured origin and a session-bound CSRF token. Browser sessions authorize the human actions used to issue agent grants. Agent requests use the resulting scoped OAuth or API credentials.

## Consequences

Changing the relying-party hostname requires re-enrollment. The first release has no password or email recovery flow. Hold on to the enrolled passkey and protect the data used for recovery. A pending invitation reserves no usable account, and an expired or consumed link cannot create a new session.

The identity tests cover setup replay, challenge replay, invite permissions, CSRF, expiry, and sign-out. The browser smoke test exercises registration and sign-in with Chromium's virtual authenticator and uses the resulting session to approve agent grants.
