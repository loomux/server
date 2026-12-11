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
example is Authentik, but nothing below depends on it. The IdP must offer discovery, the
authorization code flow with PKCE, and `response_mode=fragment` or, failing that, the query
fallback under "Configuration". An `end_session_endpoint` is needed for sign-out to reach the
IdP; without one, Loomux signs out alone and says so.

## What main has today (read at `40227ea`)

- **Password → opaque bearer token.** `POST /api/v1/login {password, device?}` checks the bcrypt
  hash in `LOOMUX_AUTH_PASSWORD_HASH` (`api/auth.go`, `api/server.go` `handleLogin`) and returns
  `{token, device}`. Only `sha256(token)` is stored (`registry.Session.TokenHash`). Every route
  but `/login`, `/version` and `/health` takes `Authorization: Bearer <token>` (`requireAuth`).
  There are no cookies, on purpose (native clients). The session has a 30-day sliding window
  and a 90-day maximum age.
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
| 3 | What does sign-out end? | The Loomux session first, then the IdP session through its `end_session_endpoint`, with the ID token as `id_token_hint` (returned to the browser in the logout URL: see "The ID token in the logout URL"). |
| 4 | The password for browsers | Kept during the migration, then retired by unsetting the hash. Setting it again is the break-glass. Deployments without an IdP keep the password as today. |
| 5 | The forward-auth proxy | Keep it in front for v1 (defence in depth). The sign-out fix doesn't depend on it either way. Optionally let `/signed-out` and the static files through without forward auth, so the sign-out confirmation always shows. Dropping the proxy is a separate, later decision. |
| 6 | The terminal (LOOM-281) | Unchanged: the link flow. An OIDC session may approve a link like a password session. |
| 7 | Bearer-token API clients | Unchanged: a session token works with or without OIDC, and the proxy's bypass rule stays. |
| 8 | IdP-side logout reaching Loomux (back-channel logout) | Deferred: not needed for this card. |

The sections below argue each one.

## The sign-in flow

Authorization code flow with PKCE (S256), Loomux as a confidential client (it has a client
secret), the code returned in the URL fragment.

1. The sign-in page (`/login`) shows **Sign in with <IdP name>** when `GET /api/v1/auth/methods`
   says OIDC is on. Before leaving, the web saves where to come back to (the path *and*
   fragment, so `/link#h=…&label=…` survives the round trip) in `sessionStorage`. Only a
   same-origin relative path is saved or followed: it must start with a single `/` (not `//`,
   not `/\`), and anything else falls back to `/`.
2. The web makes a PKCE verifier `v`: 32 bytes from `crypto.getRandomValues`, base64url without
   padding (43 characters of RFC 7636's unreserved set), kept in `sessionStorage`. It calls
   `POST /api/v1/auth/oidc/start {code_challenge: base64url(sha256(v))}`.
3. `loomuxd` checks the challenge is exactly 43 base64url characters (`400` otherwise), makes a
   `nonce` (32 bytes from `crypto/rand`) and returns `{authorization_url}`: the IdP's
   authorization endpoint with `response_type=code`, `response_mode=fragment`, `client_id`,
   `redirect_uri`, `scope=openid`, `state`, `nonce`, `code_challenge`,
   `code_challenge_method=S256`. The `state` is **sealed, not stored**: the expiry (10 minutes),
   the nonce and the challenge, authenticated with an HMAC under a key made at start-up (see
   "Unauthenticated routes" for why).
4. The web navigates to it (a full-page navigation, not a popup: see "The PWA"). The IdP signs
   the user in, with MFA, or reuses its session.
5. The IdP redirects to `<public URL>/auth/callback#code=…&state=…`, a web route. The fragment
   keeps the code out of the proxy's and the server's access logs, the same reason the link
   flow uses one. The page removes the fragment from the address bar at once
   (`history.replaceState`).
6. The web calls `POST /api/v1/auth/oidc/callback {code, state, code_verifier: v}`.
7. `loomuxd` opens the `state` (a bad HMAC, an expired or already used one: `400`), checks the
   verifier's syntax (RFC 7636: 43–128 characters of `[A-Za-z0-9-._~]`) and compares
   `base64url(sha256(code_verifier))` with the sealed challenge in constant time (`400`, and
   the IdP isn't called). Then it exchanges the code at the token endpoint with its client
   secret, the verifier and the exact registered `redirect_uri`. It validates the ID token:
   signature (the IdP's JWKS, an algorithm from the discovery document and never `none`),
   `iss` equal to the configured issuer, `aud` containing `client_id`, and when `aud` has more
   than one value an `azp` equal to `client_id` (any `azp` present must equal it), `exp`, `iat`
   within a minute of skew, and `nonce` equal to the sealed one. Then it checks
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
  shoulder is useless without `v`, which only that tab's `sessionStorage` has. The server holds
  only its hash, inside the sealed state, so it can refuse a wrong verifier before calling the
  IdP. The client secret stays on the server; the web never sees it.
- **The Loomux token never appears in a URL.** It arrives in a JSON response, as `/login`'s
  does.
- **Exact redirect URIs.** The IdP application registers exactly
  `https://<public host>/auth/callback` and `https://<public host>/signed-out`: HTTPS, no
  wildcards, no prefixes. `LOOMUX_PUBLIC_URL` must be `https://` with OIDC on (loopback
  `http://` aside, for tests).
- **Single-user v1 stays single-user.** Without the subject pin, anyone the IdP lets into the
  application would get the whole of Loomux. "Bind to the first subject that signs in" was
  rejected: whoever gets there first wins. The IdP's application policy (only the owner's
  account or group) is the second lock, not the only one.
- **No new library surprises in the core.** Validating ID tokens by hand is easy to get wrong;
  use `github.com/coreos/go-oidc/v3` with `golang.org/x/oauth2`, discovery from
  `<issuer>/.well-known/openid-configuration`, keys cached and refreshed by the library.

### Unauthenticated routes

`start` and `callback` take no token, so whoever can reach them can call them as often as they
like. The design keeps them from holding anything a flood could fill or evict:

- **No pending table.** A table of pending sign-ins, however capped, lets a stream of `start`
  calls push the owner's own sign-in out of it. The sealed `state` carries everything the
  callback needs, so `start` stores nothing. The HMAC key is random per process: a restart
  voids sign-ins in flight, and the user clicks the button again.
- **Single use, bounded.** A state is marked used before its code goes to the token endpoint,
  so each state gets one try. The used set is capped (4096, the oldest dropped): forgetting an
  old entry only weakens Loomux's replay check, and the IdP's own rule that a code works once
  still stands behind it.
- **Cheap refusals first.** A callback with a bad seal, an expired state or a wrong verifier is
  refused before any call to the IdP and costs an HMAC.
- **What a stranger can still do.** Anyone can mint a valid state and verifier with `start`, so
  a stranger can make `loomuxd` call the token endpoint once per state, with a code the IdP
  will refuse. That's bounded by their own request rate and the IdP's own limits, and it gives
  them nothing: no session without a code the IdP issued to the owner's sign-in. It is one more
  reason to keep the proxy in front (decision 5).
- **No shared failure counter.** A backoff driven by refused callbacks would let a stranger
  hold the owner's real callback at `429`, the same hole known devices closed for the password
  (LOOM-151). Nothing a stranger can send changes how the owner's callback is treated.
- **`start` has no rate limit.** It stores nothing and costs a random number and an HMAC. A
  process-wide limit would only give a stranger a way to hold the owner's `start` at `429`. It
  logs nothing per call, so a flood can't fill the logs either.

While the forward-auth proxy stays (decision 5), a stranger doesn't reach these routes at all;
the points above are for a deployment without one.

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
| `LOOMUX_OIDC_RESPONSE_MODE` | `fragment` (the default) or `query`, for an IdP that can't return the code in the fragment. With `query` the code passes through the proxy's and any access log on its way to `/auth/callback`; the operator turns query-string logging off for that path. The code alone is still useless without the verifier. |
| `LOOMUX_PUBLIC_URL` | Already exists (notification links). The redirect URI is `<public URL>/auth/callback`, the post-logout one `<public URL>/signed-out`. Required with OIDC. |

`LOOMUX_AUTH_PASSWORD_HASH` becomes optional when OIDC is on. With neither set, `loomuxd`
refuses to start, as today.

## The sign-out flow (RP-initiated logout)

1. The web makes a logout `state` (16 bytes from `crypto.getRandomValues`, base64url), keeps it
   in `sessionStorage` and calls `POST /api/v1/auth/oidc/logout {state}` with its bearer token.
   `loomuxd` checks the `state`'s syntax, does everything `/logout` does (deletes the session,
   ends its streams, waits and holds), then returns `200 {end_session_url}`: the IdP's
   `end_session_endpoint` with `client_id`, `post_logout_redirect_uri`, that `state`, and
   `id_token_hint` when the session has an ID token (an `oidc` session). Any web session gets
   the URL, whatever its origin: a browser that passed the forward-auth proxy holds an IdP
   session even if its Loomux session came from the password or a link, and the IdP ends the
   session of the browser that visits it. Without the hint, RP-Initiated Logout requires a
   conforming IdP to ask the user to confirm, and it may return to `post_logout_redirect_uri`
   only if it can check that URI some other way (here, `client_id` and the URI registered for
   it). How the deployed IdP behaves without a hint is a check before building.
2. The web clears its token and navigates to `end_session_url`. The IdP may ask "sign out?"
   first; the user may also decline, close the tab, or the IdP may fail.
3. When the IdP comes back to `/signed-out`, the page compares the returned `state` with the one
   in `sessionStorage`, then removes it (single use):
   - **They match:** "Signed out of Loomux and of <IdP name>." The IdP only redirects there
     after its logout has run.
   - **Missing or different** (opened by hand, an old tab, a forged link): "Signed out of
     Loomux. Loomux couldn't confirm that <IdP name> ended its session" and a link to the IdP's
     own sign-out page. Nothing else depends on the `state`: Loomux's own sign-out had already
     happened in step 1.
4. With the IdP session gone, the next sign-in can't reuse it, so the IdP runs its
   authentication flow again. That the flow asks for MFA is the IdP's policy for this
   application (set up in migration step 3), not something Loomux enforces: the test plan
   checks it, including after a declined or failed sign-out.

The order matters: the Loomux session ends first, on the server, so a failed, declined or
abandoned redirect still leaves Loomux signed out. If OIDC is off or the IdP has no
`end_session_endpoint`, `end_session_url` is empty and the web says "signed out of Loomux; your
sign-in provider's session is still open". `POST /api/v1/logout` stays as it is
for the terminal and other clients.

If the forward-auth proxy's own session has ended (with the IdP's, or on its own clock), the
proxy intercepts `/signed-out` and shows the IdP's sign-in page instead. The web then never
runs, can't check the `state`, and claims nothing; the user just sees the IdP asking them to
sign in, which by itself proves nothing either way. Loomux's own sign-out happened in step 1
regardless. An operator who wants the confirmation every time lets `/signed-out` and the
web's static files (`/assets/*`, the public bundle) through the proxy without forward auth;
nothing there needs a session. That exception is optional and listed under decision 5.

Why a new route rather than a body on `/logout`: `/logout` answers `204` with no body, and the
v1 contract records that. A new route is an addition.

**The ID token in the logout URL.** `id_token_hint` is the whole ID token, so this route returns
it to the browser, and the browser sends it to the IdP in a URL. It lands in that tab's history
and the IdP's access logs. That's a real disclosure, kept small on purpose:
- It goes back only to the IdP that issued it. `Referrer-Policy: no-referrer` (already on every
  response) keeps it out of any later request's `Referer`.
- Loomux asks only for `scope=openid`. That doesn't guarantee a small token: which claims an
  ID token carries is the IdP's configuration, and some add a name, email or groups whatever
  the scope. So the whole token counts as disclosed, and the IdP set-up (migration step 3)
  includes looking at a real token and removing claims Loomux doesn't use (it needs `sub`,
  plus the standard `iss`, `aud`, `exp`, `iat`, `nonce`).
- It's not a Loomux credential: `requireAuth` never accepts one, and it has usually expired by
  the time it's used, which the spec allows for a hint.
- Loomux stores it in a new `sessions` column, deletes it with the session, never logs it, and
  returns it only inside `end_session_url`, only to the session it belongs to, only at sign-out.

The alternative is `client_id` alone (the spec allows it, and `password` and `link` sessions
use it anyway): nothing to disclose, but the IdP must then ask "do you want to sign out?" and
can't tell which session to end. Recommendation: send
the hint. Choosing the alternative only means dropping the column and one URL parameter
(decision 3).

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
| `/auth/methods`, `/auth/oidc/start`, `/auth/oidc/callback`, `/version`, `/health` | Only after the IdP | Open to the internet. `start` stores nothing; `callback` needs a sealed state, the verifier and an IdP code ("Unauthenticated routes"). |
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
- **Retired:** only after the gate below, unset `LOOMUX_AUTH_PASSWORD_HASH`.
  `GET /api/v1/auth/methods` says `password: false`, the page shows only the IdP button, and
  `POST /api/v1/login` answers `403 {code: "password_login_disabled"}`. This closes the card.
  Known devices (LOOM-151) only apply to the password, so their key simply isn't made.
- **Break-glass:** if the IdP is down or misconfigured, existing sessions keep working (they never
  ask the IdP again, and their bearer header skips the proxy). To sign in a new browser, the
  operator sets the hash again (`loomuxd -hash-password`) and restarts. The restart works with
  the IdP down, because discovery never blocks start-up (below); unsetting
  `LOOMUX_OIDC_ISSUER` as well is allowed but not needed. While the proxy is in
  front, that alone isn't enough: with the IdP down, the proxy stops every request without a
  bearer header, the page itself and the password form included. So the break-glass is used
  **at an origin that doesn't go through the proxy**: the operator opens an SSH tunnel or
  port-forward to `loomuxd`'s listen address and uses the web at that loopback origin
  (`http://localhost:<port>`), signing in there with the password. That session lives in the
  loopback origin's storage and works there. The public origin stays unusable for browsers
  until the IdP is back, because its page loads need the proxy; nothing carries the token
  across, and nothing should. Non-browser clients are unaffected: terminals and scripts send
  their bearer token, which the proxy lets through. No proxy exception is added for any of
  this: the recovery needs access to the host or its private network, which is the point. The
  test plan runs it.
- **Deployments without an IdP** (the quickstart, a machine reached over a VPN) keep the
  password, unchanged. OIDC is opt-in; nothing about it is required for v1.

**The IdP unreachable.** Start-up checks only the configuration's own shape. Discovery (and the
keys) are fetched in the background and retried with backoff until they succeed, then
refreshed as the library does. Until the first success, `start` and `callback` answer `503` and
`GET /api/v1/auth/methods` says `oidc: true` with `oidc_ready: false`, so the web can say
"<IdP name> can't be reached" instead of failing silently, wherever it can load: a tab
already open, the loopback origin of the break-glass, or a deployment without the proxy. A new
browser at the public origin behind the proxy never gets that far: with the IdP down, the proxy
shows its own error. Password sign-in, when the hash is set, and every existing session work
throughout (a browser session through the proxy only as long as the proxy's own session lasts).

**The gate before retiring it:** on every phone platform the owner uses, the PWA signs in
*and* out through the IdP (see "The PWA"), or, where it can't, the linked-app fallback is
built and tested there, with a signed-in browser available to approve it. Until then the
password stays, because it is the PWA's only other way in. The break-glass path above has also
been run once on the test deployment.

What the card needs is that **no new sign-in skips the IdP**, and that a browser's sign-out
ends the IdP session that browser holds. A PWA on the fallback meets both. Its only way into
Loomux is an approval from a browser that signed in through the IdP. And while the proxy is in
front, the PWA itself passed the proxy, so it does hold an IdP session; its sign-out ends it
the same way as any web session's, through `end_session_url` with `client_id` and no hint
(see "The sign-out flow"), and `/signed-out` confirms it by the `state`.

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
- When `auth/methods` says OIDC is on, logout calls `POST /api/v1/auth/oidc/logout` whatever
  the session's origin, waits for it (unlike today's fire-and-forget), and navigates to
  `end_session_url` if it isn't empty. With OIDC off it calls `POST /api/v1/logout` as today.
  The devices page shows each session's new `origin` field.
- `ProtectedRoute` saves the full return path, fragment included, before sending the user to
  sign in, so `/link#h=…` comes back intact.

### The PWA

The PWA is the same origin and the same `localStorage`, so the flow is the web's. What's
different is leaving the app for the IdP:
- **The redirect must be a top-level navigation.** A popup in a standalone app opens a separate
  browser with separate storage. The expectation is that a navigation to another origin is
  shown inside the app's window (a browser bar appears) and that the callback, inside the
  manifest's scope (`/`), returns to the app with its storage. That is how current mobile
  browsers usually behave, but it differs by platform and version, so it's an expectation to
  verify, not a fact the design rests on.
- **What to check on real phones** (both iOS and Android): that the callback lands in the
  installed app and not in the system browser; that `sessionStorage` (the verifier, the return
  path) survives the trip; that sign-out's trip to the IdP comes back to the app. iOS keeps an
  installed app's storage apart from Safari's, so a callback that lands in Safari would sign in
  Safari instead.
- **If a platform can't do it:** the PWA can sign in like the terminal: show a code, open
  `/link` on a browser that is signed in, approve (`client_kind: app`). The link flow already
  exists; the PWA would only need its half of it. It's built only if the check above fails,
  and then it must be built and tested before the password is retired (the gate under "The
  password for browser clients"), since it needs a second, signed-in browser to approve. Its
  session's origin is `link`, so it has no ID token, but its sign-out still sends the app to
  the IdP's sign-out like any web session (see that gate).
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

## API changes

| Route | Auth | Request | Response |
|---|---|---|---|
| `GET /api/v1/auth/methods` | none | | `200 {password: bool, oidc: bool, oidc_ready: bool, oidc_name: string}` |
| `POST /api/v1/auth/oidc/start` | none | `{code_challenge}` | `200 {authorization_url}`; `400` bad challenge; `404` OIDC off; `503` IdP not reached yet |
| `POST /api/v1/auth/oidc/callback` | none | `{code, state, code_verifier}` | `200 {token}`; `400` bad, expired or used state, or a bad verifier; `403` wrong subject; `404` OIDC off; `502` the IdP failed; `503` IdP not reached yet |
| `POST /api/v1/auth/oidc/logout` | bearer | `{state}` | `200 {end_session_url}` (may be empty; carries the ID token, see sign-out); `400` bad state |
| `POST /api/v1/login` | none | as today | adds `403 password_login_disabled` |
| `GET /api/v1/sessions` | bearer | as today | each row adds `origin` (`login`, `link`, `oidc`) |
| `POST /api/v1/sessions` | bearer | as today | the `201` row adds `origin` too (the same `sessionSummary`); an `oidc` caller now succeeds where it would otherwise get `403` |

In the contract's terms every line above is new, none gone or changed, so `TestAPIv1Contract`
records them with `-update`. Two are also changes of **behaviour** that the golden file can't
see, and the review of S1 should look at them as such:
- `POST /api/v1/login` answers `403` where it used to check a password, but only on a
  deployment whose operator unset the hash, which today can't start at all.
- `POST /api/v1/sessions` lets one more origin approve a link. It widens who may call it, from
  "signed in with the password" to "signed in first-hand", which is what the rule meant.

Schema: one migration adding `sessions.id_token TEXT NOT NULL DEFAULT ''`. `origin` is already
free text; `oidc` is a new value, and existing rows stay `login` or `link`.

`/api/v1/auth/methods` and `/version` both answer without a token, but through the proxy they
still need its session. The web always has it; a non-browser client sends its bearer token, as
the terminal already does for `/version`.

## Migration order

Each step is its own change and can stop there.

1. **S1, server (this repo).** Config (a malformed or missing setting fails start-up, as a bad
   password hash does), discovery that never blocks start-up (see "The IdP unreachable"),
   the four routes, `origin: oidc`, the `id_token` column, link approval from `oidc`, and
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
6. **PROD, password retired**, once the gate under "The password for browser clients" is met
   (the PWA on every phone platform the owner uses, the break-glass run once). Unset the hash
   and restart, then run the retired-password tests below on PROD. LOOM-332 is done here.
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
- Refused `start`: a challenge that isn't 43 base64url characters.
- Refused `callback`, each before the token endpoint is called: a state with a bad HMAC, an
  expired one, one already used, one sealed by another process (a restart); a verifier that's
  too short, too long or outside RFC 7636's character set; a well-formed verifier that doesn't
  match the challenge.
- Refused ID tokens: wrong `iss`; `aud` without `client_id`; several audiences and no `azp`, or
  an `azp` that isn't `client_id`; wrong `nonce`; expired; `iat` in the future; a bad signature;
  `alg: none`; another `sub` (`403`, and the log line has `sub` but no token).
- The token endpoint failing or timing out: `502`, no session.
- Discovery failing at start-up: `loomuxd` starts, `auth/methods` says `oidc_ready: false`,
  `start` and `callback` answer `503`, password sign-in (with a hash) works; discovery
  succeeding later makes `oidc_ready: true` without a restart. A malformed issuer URL or a
  missing variable still refuses to start.
- `LOOMUX_OIDC_RESPONSE_MODE=query` puts `response_mode=query` in the authorization URL.
- A flood: thousands of `start` calls, then the owner's own start → callback still succeeds
  (nothing was stored or evicted); thousands of refused callbacks, then the owner's own
  callback still succeeds (no shared backoff); a state tried once with a bad code is refused
  the second time without calling the IdP.
- Two sign-ins in flight at once (two tabs) both succeed; each state works once.
- Sign-out: the session, its streams and holds end; `end_session_url` carries `id_token_hint`,
  `client_id`, `post_logout_redirect_uri` and the caller's `state`; a malformed `state` is
  `400`; a `password` or `link` session gets the same URL without `id_token_hint`;
  `end_session_url` is empty with OIDC off or without an `end_session_endpoint`.
- `/login` with no hash: `403 password_login_disabled`. Config: issuer without the other
  variables refuses to start; neither method refuses to start.
- Link approval: from `login` and `oidc`, `201`; from `link`, `403`.
- `TestAPIv1Contract` records only additions.
- Secrets: the client secret, codes, verifiers, Loomux tokens and ID tokens appear in no log
  line. In responses, the Loomux token appears only in `callback`'s `{token}`, and the ID token
  only inside `end_session_url`, only to its own session.

### On the test deployment (with the owner, who has the MFA device)

**With both methods on:**

1. `GET /api/v1/auth/methods` says both methods are on.
2. Desktop browser, no IdP session: one MFA prompt, signed in, `Settings → Devices` shows an
   `oidc` web session.
3. **The card's case, reversed:** sign out. The Loomux session is gone from the devices list,
   the IdP's own page asks to sign in, and signing in to Loomux asks for MFA again. With the
   proxy's session still alive, `/signed-out` shows and says both sessions ended. With it gone,
   the proxy shows the IdP's sign-in page instead and the web claims nothing. If the optional
   proxy exception for `/signed-out` is set up, the confirmation shows in both cases.
4. Sign out and **decline** at the IdP's "sign out?" prompt (if it shows one), and once with the
   IdP unreachable mid-redirect: Loomux is signed out either way, and `/signed-out` (opened by
   hand) says it couldn't confirm the IdP's sign-out.
5. A second IdP account (if the application's policy lets one in for the test): refused, and
   the log names its `sub`.
6. Fiddle with the callback: reload it (the state is used up), edit the code, open it in another
   tab (no verifier there). Each is a clean error, never a session.
7. `/link` from a signed-out browser: sign in through the IdP, come back to `/link` with the same
   code shown, approve a terminal (`loomux login`). The terminal works; a linked session can't
   approve another.
8. A bearer client (`curl` with a linked token) and an open conversation stream work through
   the proxy as before.
9. The phone PWA on each platform the owner uses: install, sign in, land back in the app,
   sign out through the IdP and come back to `/signed-out` in the app (the gate for retiring
   the password).
10. Revoke the desktop session from the phone: the desktop is signed out of Loomux, and its IdP
    session is untouched (the expected limit).

**With the password retired (unset the hash, restart), on TEST and again on PROD at step 6:**

11. Only the IdP button shows; `POST /api/v1/login` answers `403`.
12. The whole card case again, in the final configuration: sign in (one MFA prompt), sign out,
    the IdP's own page asks to sign in, the next Loomux sign-in asks for MFA. Once with the
    proxy's session alive and once with it gone. There's no password form to fall back to at
    any point.
13. The phone PWA: sign in and out once more, as in 9. On a platform using the linked-app
    fallback instead, approve it from a browser signed in through the IdP, then sign out from
    the app: it goes through the IdP's sign-out with a "sign out?" prompt. Check, separately:
    - the IdP session in the app ended (the IdP's own page, opened in the app, asks to sign in);
    - Loomux needs a new approval to sign the app in again;
    - with the proxy's session ended too, reopening the app makes the proxy ask for the IdP
      sign-in with MFA, and the web claims nothing at `/signed-out`; with the proxy's session
      still alive, the app loads without a proxy prompt and `/signed-out` confirms by the
      `state` (or, with the optional `/signed-out` exception, it confirms in both cases).
14. **The IdP unavailable**, then `loomuxd` restarted while it is still down (it starts):
    - a linked terminal and a bearer script keep working through the proxy;
    - an already open desktop tab whose proxy session is still alive keeps working, and its
      sign-in page (after signing out) says the IdP can't be reached (`oidc_ready: false`);
    - a new browser at the public origin gets the proxy's own error and never reaches Loomux
      (expected).
    Bring the IdP back: OIDC sign-in works again without a restart.
15. **The break-glass,** with the IdP still down: set the hash again, restart, open an SSH tunnel
    to `loomuxd`'s listen address and use the web at that loopback origin: it says the IdP
    can't be reached and offers the password, which signs in; the session works at that
    origin. The public origin still doesn't load for a new browser (expected). Unset the hash
    again afterwards and restore the IdP.

## Checks before building (facts, not preferences)

- The IdP honours `response_mode=fragment` for the code flow: confirm the redirect carries
  `#code=…` on the test deployment. If it doesn't, set `LOOMUX_OIDC_RESPONSE_MODE=query`, turn
  off query-string logging for `/auth/callback` in the proxy, and run the sign-in tests again in
  that mode. The web reads the code from wherever the configured mode puts it.
- The IdP's `end_session_endpoint` ends the IdP session and honours `post_logout_redirect_uri`
  with `id_token_hint`. With Authentik this depends on the provider's invalidation flow;
  confirm on the test deployment.
- The same **without** `id_token_hint` (`client_id` only), as a `password` or `link` session
  sends it: the IdP asks for confirmation, ends the session on "yes", and returns to the
  registered `post_logout_redirect_uri` with the `state`. If it won't return without a hint,
  `/signed-out` can't confirm those sign-outs: the user stays on the IdP's page, and the
  linked-app PWA fallback isn't accepted for the gate until that's resolved.
- Whether the proxy's own session ends when the IdP session does. The design doesn't depend on
  it (see "The forward-auth proxy"); write down what happens.
- The `sub` the IdP issues for the owner is stable (Authentik lets the provider choose the
  subject mode: use a hashed user id or the user's UUID, not the username or email, which can
  change).
- The PWA checks above, on each phone platform, before step 6 of the migration.
- That the IdP application's authentication flow asks for MFA every time it runs, not only for
  some sources or devices: the sign-out fix relies on it.

## Deferred

- Back-channel logout (IdP → Loomux), with a stored `sid`.
- Tying a Loomux session's lifetime to the IdP session's.
- Several users or roles: v1 is single-user, and the subject pin is what keeps it so.
- Dropping the forward-auth proxy (decision 5).
- OIDC sign-in for native mobile apps (they would use the same routes with a custom-scheme
  redirect URI and PKCE; no app exists yet).
