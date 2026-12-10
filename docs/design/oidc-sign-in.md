# Native OIDC sign-in and sign-out (LOOM-332)

**Status:** design for review, 2026-12-10; nothing here is built yet · **Ticket:** LOOM-332
(GitHub #580)
**Builds on:** the API's auth design (`api/README.md`, "Design"), the terminal's link flow
(`docs/design/tui-client-design.md`, "Auth"; LOOM-261, LOOM-268, LOOM-281), known devices
(LOOM-151), session lifetimes (LOOM-175).

## The problem

A deployment that follows the README's advice puts an authenticating proxy with multi-factor
login in front of Loomux (forward auth: a reverse proxy asks an identity provider, the IdP,
whether each request may pass). Signing out of Loomux deletes the Loomux session, but the
proxy's own session, and the IdP session behind it, stay alive. The next visit goes straight
past the proxy to the Loomux password form: the password alone signs in again, with no MFA
prompt. This was seen in a real deployment's upgrade check.

The proxy and Loomux each keep a session, and neither knows about the other. The fix is to make
the IdP the browser's sign-in: Loomux becomes an OpenID Connect relying party (RP), and its
sign-out also ends the IdP session (OpenID Connect RP-Initiated Logout 1.0). The worked
example is Authentik, but nothing below depends on it: any IdP with discovery, the
authorization code flow, PKCE and an `end_session_endpoint` will do.

## What main has today (read at `40227ea`)

- **Password → opaque bearer token.** `POST /api/v1/login {password, device?}` checks the bcrypt
  hash in `LOOMUX_AUTH_PASSWORD_HASH` (`api/auth.go`, `api/server.go` `handleLogin`) and returns
  `{token, device}`. Only `sha256(token)` is stored (`registry.Session.TokenHash`). Every other
  route takes `Authorization: Bearer <token>` (`requireAuth`). There are no cookies, on purpose
  (native clients). The session has a 30-day sliding window and a 90-day maximum age.
- **Sessions know where they came from** (LOOM-268, migration `00037`): `origin` is `login` or
  `link`, `client_kind` is `web`, `tui`, `app` or empty. Only an `origin: login` session may
  approve a link (`handleLinkSession`), so a stolen terminal token can't mint successors.
- **The web keeps its token in `localStorage`** (`loomux/web` `src/lib/auth.tsx`). Its logout
  clears the token and calls `POST /api/v1/logout` without waiting. A `401` clears it and shows
  `/login`. The `/link` page approves a terminal (`POST /api/v1/sessions`).
- **The PWA** is the same web app installed (`manifest.json`: scope `/`, `display: standalone`).
  Its service worker caches nothing and handles no requests (`public/sw.js`).
- **The proxy's bypass rule.** Requests to `/api/v1/` that carry a bearer header skip the proxy,
  and `loomuxd` checks the token itself. Everything else, the web's static files and
  `POST /api/v1/login` included, goes through the proxy's browser flow. The terminal's link flow
  relies on this: it polls with a token that doesn't exist yet and gets `401` from `loomuxd`, not
  the proxy's login page.
- **The seam was planned.** `api/README.md`: "however a future auth method proves identity (an
  OAuth callback, say), it ends the same way this one does: mint a token, `CreateSession`,
  return it to the client." This design keeps that: OIDC replaces `checkPassword`, nothing else.

## Decisions this memo asks for

| # | Question | Recommendation |
|---|---|---|
| 1 | How does the browser get its bearer token after the IdP? | The web runs the redirect and keeps the PKCE verifier; `loomuxd` exchanges the code and returns a normal session token. No cookies, no token in a URL. |
| 2 | Who may sign in? | Exactly one IdP subject, pinned in config (`LOOMUX_OIDC_SUBJECT`), plus the IdP's own policy for the application. |
| 3 | What does sign-out end? | The Loomux session first, then the IdP session through its `end_session_endpoint`. |
| 4 | The password for browsers | Kept during the migration, then retired by unsetting the hash. Setting it again is the break-glass. Deployments without an IdP keep the password as today. |
| 5 | The forward-auth proxy | Keep it in front for v1 (defence in depth). The sign-out fix doesn't depend on it either way. Dropping it is a separate, later decision. |
| 6 | The terminal (LOOM-281) | Unchanged: the link flow. An OIDC session may approve a link like a password session. |
| 7 | Bearer-token API clients | Unchanged: a session token works with or without OIDC, and the proxy's bypass rule stays. |
| 8 | IdP-side logout reaching Loomux (back-channel logout) | Deferred: not needed for this card. |

The sections below argue each one.

## The sign-in flow

Authorization code flow with PKCE (S256), Loomux as a confidential client (it has a client
secret), the code returned in the URL fragment.

1. The sign-in page (`/login`) shows **Sign in with <IdP name>** when `GET /api/v1/auth/methods`
   says OIDC is on. Before leaving, the web saves where to come back to (the path *and*
   fragment, so `/link#h=…&label=…` survives the round trip) in `sessionStorage`.
2. The web makes a PKCE verifier `v` (43–128 random characters) and keeps it in
   `sessionStorage`. It calls `POST /api/v1/auth/oidc/start {code_challenge: base64url(sha256(v))}`.
3. `loomuxd` makes `state` and `nonce`, remembers `{nonce, code_challenge}` under `state` for
   10 minutes, single use, and returns `{authorization_url}`: the IdP's authorization endpoint
   with `response_type=code`, `response_mode=fragment`, `client_id`, `redirect_uri`,
   `scope=openid`, `state`, `nonce`, `code_challenge`, `code_challenge_method=S256`.
4. The web navigates to it (a full-page navigation, not a popup: see "The PWA"). The IdP signs
   the user in, with MFA, or reuses its session.
5. The IdP redirects to `<public URL>/auth/callback#code=…&state=…`, a web route. The fragment
   keeps the code out of the proxy's and the server's access logs, the same reason the link
   flow uses one. The page removes the fragment from the address bar at once
   (`history.replaceState`).
6. The web calls `POST /api/v1/auth/oidc/callback {code, state, code_verifier: v}`.
7. `loomuxd` takes the pending entry for `state` (unknown or expired: `400`), checks
   `sha256(code_verifier)` against the stored challenge, and exchanges the code at the token
   endpoint with its client secret and the verifier. It validates the ID token: signature
   (the IdP's JWKS), `iss`, `aud` (and `azp` when present), `exp`, `iat`, `nonce`. Then it checks
   `sub` against `LOOMUX_OIDC_SUBJECT`; another subject gets `403` and a log line with the
   presented `iss` and `sub` (neither is a secret), so an operator can find the right value.
8. It makes a session exactly as `handleLogin` does: `origin: oidc`, `client_kind: web`, plus
   the ID token kept for sign-out (below). It returns `{token}`. The web stores it as today and
   goes to the saved path.

Why this shape:

- **The token stays a bearer token.** Every client, every route and `requireAuth` stay as they
  are. Cookies were ruled out for native clients, and a server-side callback that set one
  would add a second session type to the web only.
- **The verifier stays in the browser that started.** A code read off a screen, a log or a
  shoulder is useless without `v`, which only that tab's `sessionStorage` has. The server keeps
  only its hash, so it can refuse a wrong verifier before calling the IdP. The client secret
  stays on the server; the web never sees it.
- **The token never appears in a URL.** It arrives in a JSON response, as `/login`'s does.
- **Single-user v1 stays single-user.** Without the subject pin, anyone the IdP lets into the
  application would get the whole of Loomux. "Bind to the first subject that signs in" was
  rejected: whoever gets there first wins. The IdP's application policy (only the owner's
  account or group) is the second lock, not the only one.
- **No new library surprises in the core.** Validating ID tokens by hand is easy to get wrong;
  use `github.com/coreos/go-oidc/v3` with `golang.org/x/oauth2`, discovery from
  `<issuer>/.well-known/openid-configuration`, keys cached and refreshed by the library.

Pending sign-ins live in memory, at most 256 (the oldest is dropped), like `loginDevices`. A
restart loses them; the user clicks the button again. `start` and `callback` are
unauthenticated: the cap bounds the memory, and a throttle of their own (the same exponential
backoff as `loginThrottle`, driven by refused callbacks) answers `429` to a flood. It is kept
separate from the password's so neither can hold the other back.

### Configuration

All optional. OIDC is on when the issuer is set, and then the rest are required (`loomuxd`
refuses to start otherwise, as it does for a bad password hash today).

| Variable | Meaning |
|---|---|
| `LOOMUX_OIDC_ISSUER` | The issuer URL, e.g. `https://idp.example.com/application/o/loomux/` |
| `LOOMUX_OIDC_CLIENT_ID` | The client id the IdP gave Loomux |
| `LOOMUX_OIDC_CLIENT_SECRET_FILE` | A file holding the client secret (a mounted secret). Never logged or returned. |
| `LOOMUX_OIDC_SUBJECT` | The one `sub` allowed to sign in |
| `LOOMUX_OIDC_NAME` | The button's label, e.g. `Authentik`; default `single sign-on` |
| `LOOMUX_PUBLIC_URL` | Already exists (notification links). The redirect URI is `<public URL>/auth/callback`, the post-logout one `<public URL>/signed-out`. Required with OIDC. |

`LOOMUX_AUTH_PASSWORD_HASH` becomes optional when OIDC is on. With neither set, `loomuxd`
refuses to start, as today.

## The sign-out flow (RP-initiated logout)

1. The web calls `POST /api/v1/auth/oidc/logout` with its bearer token. `loomuxd` does
   everything `/logout` does (deletes the session, ends its streams, waits and holds), then
   returns `200 {end_session_url}`: the IdP's `end_session_endpoint` with `id_token_hint` (the
   ID token stored with the session), `client_id`, `post_logout_redirect_uri` and a `state`.
2. The web clears its token and navigates to `end_session_url`. The IdP ends its session and
   comes back to `/signed-out`, which says so and offers **Sign in**.
3. The next sign-in has no IdP session to reuse, so the IdP asks for the password and MFA
   again. That is the behaviour the card asks for.

The order matters: the Loomux session ends first, on the server, so a failed or abandoned
redirect still leaves Loomux signed out. If the IdP has no `end_session_endpoint`, or the
session wasn't made through OIDC, `end_session_url` is empty and the web says "signed out of
Loomux; your sign-in provider's session is still open". `POST /api/v1/logout` stays as it is
for the terminal and other clients.

Why a new route rather than a body on `/logout`: `/logout` answers `204` with no body, and the
v1 contract records that. A new route is an addition.

The stored ID token is not a Loomux credential (`requireAuth` never accepts one), and it has
usually expired by the time it's used, which the spec allows for a hint. It only tells the IdP
which session to end. It is
kept in a new `sessions` column, deleted with the session, and never returned by the API.
Without it, `client_id` alone is allowed by the spec, but most IdPs then ask "do you want to
sign out?" first, which is acceptable as a fallback.

**What sign-out does not do:**
- **Revoking another device** (`DELETE /api/v1/sessions/{id}`) ends that Loomux session only. The
  IdP session belongs to that device's browser, and this request can't reach it.
- **Signing out of the IdP elsewhere** (another application, the IdP's own page) doesn't end
  Loomux sessions. Loomux sessions keep their own lifetimes, as linked terminal sessions do.
  OpenID Connect Back-Channel Logout would let the IdP tell Loomux; it needs a stored `sid` per
  session and an unauthenticated route the IdP posts to. Deferred (decision 8).
- **Other applications' sessions.** Ending the IdP session signs the browser out of single
  sign-on. Applications that keep their own session, the proxy's included, keep it until they
  next ask the IdP. That's the IdP's normal behaviour, not something Loomux changes.

## The forward-auth proxy

The sign-out fix doesn't need the proxy to change. With the proxy kept and its own session still
alive after a Loomux sign-out, the next visit loads the web, but signing in goes through the IdP,
whose session has ended, so MFA is asked again. With the proxy's session gone too, the proxy asks
first, and the Loomux sign-in then reuses the fresh IdP session silently. Either way the user sees
one MFA prompt.

So the question is only what the proxy still adds:

| | Keep it (recommended for v1) | Drop it for the Loomux host |
|---|---|---|
| Static web files | Only after the IdP | Anyone can load the (public) web bundle |
| `/auth/methods`, `/auth/oidc/start`, `/auth/oidc/callback`, `/version`, `/health` | Only after the IdP | Open to the internet. `callback` needs a valid code and verifier; `start` is capped. |
| Routes with a bearer header | Bypass the proxy, as today | The same |
| `/login` while the password is still on | Only after the IdP | Open to the internet, with only the backoff |
| Sign-in prompts | One (see above) | One |
| Moving parts | Two sessions in the browser | One |

Every bearer-carrying request already skips the proxy, so `requireAuth` is already what
protects every authenticated route. The proxy's real job today is to keep strangers away from
the password form. Once the password is retired, the proxy mostly guards static files and a few
unauthenticated routes, so dropping it becomes reasonable. Still, the README tells operators not
to expose Loomux "as it is", and keeping a second lock costs no extra prompt. Recommendation:
keep it through v1. Revisit dropping it after OIDC has run in production for a while, as its
own change with its own review of the unauthenticated routes.

While the proxy stays, its rules don't change. The new unauthenticated routes are called by a
browser that has already passed the proxy, so they need no bypass.

## The password for browser clients

- **Migration:** both methods on. The sign-in page shows the IdP button first and the password
  behind "Use the password instead", so the owner can fall back while testing. The card's bug
  is still open in this phase: a password sign-in after an OIDC sign-out skips the MFA again.
- **Retired:** unset `LOOMUX_AUTH_PASSWORD_HASH`. `GET /api/v1/auth/methods` says
  `password: false`, the page shows only the IdP button, and `POST /api/v1/login` answers
  `403 {code: "password_login_disabled"}`. This closes the card. Known devices (LOOM-151) only
  apply to the password, so their key simply isn't made.
- **Break-glass:** if the IdP is down or misconfigured, existing sessions keep working (they never
  ask the IdP again). To sign in a new browser, the operator sets the hash again
  (`loomuxd -hash-password`) and restarts. That needs access to the host, which is the point.
- **Deployments without an IdP** (the quickstart, a laptop on a tailnet) keep the password,
  unchanged. OIDC is opt-in; nothing about it is required for v1.

Existing password sessions are not ended by the switch. They keep working until they expire or
are revoked from **Settings → Devices**, where the owner can sign them out after the first
successful OIDC sign-in.

## Clients

### The web

Changes in `loomux/web`, for one PR after the server's:
- `/login` reads `GET /api/v1/auth/methods` and shows the IdP button, the password form, or
  both.
- New routes outside `ProtectedRoute`: `/auth/callback` (step 5–8 above, with a clear error for
  `400`, `403` and an IdP error in the fragment) and `/signed-out`.
- Logout calls `POST /api/v1/auth/oidc/logout` for an OIDC session, waits for it (unlike today's
  fire-and-forget), and navigates to `end_session_url`. The session's origin comes from a new
  `origin` field in `GET /api/v1/sessions` (the `current` row).
- `ProtectedRoute` saves the full return path, fragment included, before sending the user to
  sign in, so `/link#h=…` comes back intact.

### The PWA

The PWA is the same origin and the same `localStorage`, so the flow is the web's. What's
different is leaving the app for the IdP:
- **The redirect must be a top-level navigation.** A popup in a standalone app opens a separate
  browser with separate storage. A navigation to another origin is shown inside the app's
  window (a browser bar appears), and the callback is inside the manifest's scope (`/`), so it
  returns to the app with its storage.
- **What to check on real phones** (both iOS and Android): that the callback lands in the
  installed app and not in the system browser; that `sessionStorage` (the verifier, the return
  path) survives the trip; that sign-out's trip to the IdP comes back to the app. iOS keeps an
  installed app's storage apart from Safari's, so a callback that lands in Safari would sign in
  Safari instead.
- **If a platform can't do it:** the PWA can sign in like the terminal: show a code, open
  `/link` on a browser that is signed in, approve (`client_kind: app`). The link flow already
  exists; the PWA would only need its half of it. Use it only if the check above fails.
- The service worker handles no requests and needs no change.

### The terminal (LOOM-281)

The link flow stays as it is. The terminal never talks to the IdP and never holds a password.
The approving browser now signs in through the IdP itself instead of through the proxy, so the
approval still sits behind MFA.

One server change: `handleLinkSession` accepts `origin` `login` **or** `oidc`. An `oidc` session
is a first-hand sign-in like a password one; a `link` session still can't approve another.

A device-code flow at the IdP (RFC 8628) was considered and rejected. The terminal would get IdP
tokens and need a new unauthenticated Loomux route to swap them for a session, the kind of
proxy-bypassing endpoint the TUI design rules out. It adds nothing the link flow lacks.

### Bearer-token API clients (LOOM-261's constraints)

Scripts and other clients that hold a session token (made by the link flow, with
`client_kind` empty or `app`) don't change: `requireAuth` checks the token, and the proxy's
bypass rule still lets bearer-carrying requests through. They never see the IdP. Their tokens
keep their own 30-day sliding and 90-day maximum lifetimes, and the owner revokes them from
**Settings → Devices**.

The one thing to keep in mind: an IdP sign-out doesn't reach them (see "What sign-out does not
do"). That is the intended behaviour: a terminal on another machine shouldn't be signed out
because a browser was.

## API changes (all additions, recorded with `-update`)

| Route | Auth | Request | Response |
|---|---|---|---|
| `GET /api/v1/auth/methods` | none | | `200 {password: bool, oidc: bool, oidc_name: string}` |
| `POST /api/v1/auth/oidc/start` | none | `{code_challenge}` | `200 {authorization_url}`; `400` bad challenge; `404` OIDC off; `429` |
| `POST /api/v1/auth/oidc/callback` | none | `{code, state, code_verifier}` | `200 {token}`; `400` unknown state or bad verifier; `403` wrong subject; `404` OIDC off; `502` the IdP failed |
| `POST /api/v1/auth/oidc/logout` | bearer | | `200 {end_session_url}` (may be empty) |
| `POST /api/v1/login` | none | as today | adds `403 password_login_disabled` |
| `GET /api/v1/sessions` | bearer | as today | each row adds `origin` (`login`, `link`, `oidc`) |
| `POST /api/v1/sessions` | bearer | as today | `403` now also allows `oidc` callers |

Schema: one migration adding `sessions.id_token TEXT NOT NULL DEFAULT ''`. `origin` is already
free text; `oidc` is a new value, and existing rows stay `login` or `link`.

`/api/v1/auth/methods` and `/version` both answer without a token, but through the proxy they
still need its session. The web always has it; a non-browser client sends its bearer token, as
the terminal already does for `/version`.

## Migration order

Each step is its own change and can stop there.

1. **S1, server (this repo).** Config, discovery at start-up (a bad issuer fails start-up
   loudly), the four routes, `origin: oidc`, the `id_token` column, link approval from `oidc`,
   `/login`'s `403` when the hash is unset. Nothing changes for a deployment without
   `LOOMUX_OIDC_ISSUER`. Unit tests against a fake IdP (below); `api/README.md` and
   `docs/deploy/` describe the settings; a `changes/` fragment.
2. **W1, web.** The sign-in choice, `/auth/callback`, `/signed-out`, the logout navigation, the
   return path. Tests with recorded API fixtures.
3. **IdP set-up for the test deployment** (the operator, outside this repo). An OIDC
   application for Loomux: confidential client, redirect URI `<test URL>/auth/callback`,
   post-logout redirect URI `<test URL>/signed-out`, the authentication flow that asks for MFA,
   and a policy binding the application to the owner's account.
4. **TEST.** Both methods on; the test plan below.
5. **PROD with both methods.** The owner signs in through the IdP on the desktop and the phone
   PWA, then revokes the old password sessions from Settings → Devices. Linked terminals keep
   working.
6. **PROD, password retired.** Unset the hash and restart. LOOM-332 is done here.
7. **Later, separately:** back-channel logout; whether to drop the proxy (decision 5).

Rollback at any step: unset `LOOMUX_OIDC_ISSUER` (and set the hash if it was unset). OIDC
sessions already made keep working until they expire or are revoked, and sign-out falls back to
Loomux-only.

## Test plan

### Unit and contract (S1, in CI)

A fake IdP in the tests (`httptest`): discovery, JWKS with a test key, an authorization
endpoint that's never visited (the test calls `callback` directly), and a token endpoint
that returns ID tokens built per case.

- Happy path: start → callback → a session with `origin: oidc`, `client_kind: web`; the token
  works on `requireAuth` routes.
- Refused: unknown, expired and reused `state`; a verifier that doesn't match the challenge (the
  token endpoint is not called); wrong `iss`, `aud`, `nonce`, an expired token, a bad signature;
  another `sub` (`403`, and the log line has `sub` but no token).
- The token endpoint failing or timing out: `502`, no session.
- The pending cap: the 257th `start` drops the oldest.
- Sign-out: the session, its streams and holds end; `end_session_url` carries `id_token_hint`,
  `client_id`, `post_logout_redirect_uri`; empty without an `end_session_endpoint` and for a
  password session.
- `/login` with no hash: `403 password_login_disabled`. Config: issuer without the other
  variables refuses to start; neither method refuses to start.
- Link approval: from `login` and `oidc`, `201`; from `link`, `403`.
- `TestAPIv1Contract` records only additions.
- Secrets: the client secret, codes, verifiers and tokens appear in no log line and no response
  other than `callback`'s `{token}`.

### On the test deployment (with the owner, who has the MFA device)

1. `GET /api/v1/auth/methods` says both methods are on.
2. Desktop browser, no IdP session: one MFA prompt, signed in, `Settings → Devices` shows an
   `oidc` web session.
3. **The card's case, reversed:** sign out. The Loomux session is gone from the devices list, the
   IdP's own page asks to sign in, and signing in to Loomux asks for MFA again. Repeat with the
   proxy's session still alive and with it gone.
4. A second IdP account (if the application's policy lets one in for the test): refused, and
   the log names its `sub`.
5. Fiddle with the callback: reload it (the state is used up), edit the code, open it in another
   tab (no verifier there). Each is a clean error, never a session.
6. `/link` from a signed-out browser: sign in through the IdP, come back to `/link` with the same
   code shown, approve a terminal (`loomux login`). The terminal works; a linked session can't
   approve another.
7. A bearer client (`curl` with a linked token) and an open conversation stream work through
   the proxy as before.
8. The phone PWA on each platform the owner uses: install, sign in, land back in the app,
   sign out through the IdP and come back to `/signed-out` in the app.
9. Unset the hash: only the IdP button shows; `POST /api/v1/login` answers `403`. Set it again:
   the password works (the break-glass).
10. Make the IdP unreachable: existing sessions keep working; a new sign-in shows a clear error,
    not a blank page.
11. Revoke the desktop session from the phone: the desktop is signed out of Loomux, and its IdP
    session is untouched (the expected limit).

## Checks before building (facts, not preferences)

- The IdP honours `response_mode=fragment` for the code flow. Authentik's provider has a
  response-mode setting; confirm the redirect carries `#code=…` on the test deployment. If it
  can't, use the query string and make sure neither the proxy nor `loomuxd` logs query strings
  for `/auth/callback`.
- The IdP's `end_session_endpoint` ends the IdP session and honours `post_logout_redirect_uri`
  with `id_token_hint`. With Authentik this depends on the provider's invalidation flow;
  confirm on the test deployment.
- Whether the proxy's own session ends when the IdP session does. The design doesn't depend on
  it (see "The forward-auth proxy"); write down what happens.
- The `sub` the IdP issues for the owner is stable (Authentik lets the provider choose the
  subject mode: use a hashed user id or the user's UUID, not the username or email, which can
  change).
- The PWA checks above, on each phone platform, before step 6 of the migration.

## Deferred

- Back-channel logout (IdP → Loomux), with a stored `sid`.
- Tying a Loomux session's lifetime to the IdP session's.
- Several users or roles: v1 is single-user, and the subject pin is what keeps it so.
- Dropping the forward-auth proxy (decision 5).
- OIDC sign-in for native mobile apps (they would use the same routes with a custom-scheme
  redirect URI and PKCE; no app exists yet).
