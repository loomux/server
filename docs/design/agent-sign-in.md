# Agent sign-in: prepared login and auth status (LOOM-316)

**Status:** implemented in the PR for #555, for review; the pane size and login-URL parts (LOOM-317)
extended in the PR for #566 · **Ticket:** LOOM-316 (Vikunja Loomux #283 / id 2714, GitHub #555),
LOOM-317 (Vikunja Loomux #2724, GitHub #566)
**Builds on:** LOOM-86 (agent probe with its auth check), LOOM-97/109 (the sign-in and usage-limit
detectors), LOOM-71 (install offers), LOOM-93 (the orphan sweep).

The user's design (2026-11-20): *"we tmux attach to sign in, the orchestrator opens the agent and
prepares it for login, we can have methods and functions for agent auth status."*

## What main already has (read at `78da37b`)

- **The probe asks the CLI** (LOOM-86, `router/availability.go`). Every probe of an agent CLI (before
  each fresh launch, every 5 min with the target's health, `POST /targets/{id}/probe`) runs its auth
  check through the resolved binary: `claude auth status` (JSON, `"loggedIn"`) and `codex login status`
  (`Logged in using …` / `Not logged in`). Only the classification is kept: `target_agents.auth_status`
  = `logged_in | logged_out | unknown`. The output, which carries the account's email, is never
  stored or logged. `GET /targets/{id}/agents` shows it.
- **Nothing acts on it.** A launch probes, records `logged_out`, then launches the agent anyway.
- **The turn detects sign-in screens** (LOOM-97, `agents.DetectPrompt`): Claude Code's onboarding and
  login-method screens, `Please run /login`, `OAuth token has expired`, `Invalid API key`, Codex's
  `Sign in with ChatGPT`. The task fails with `login_required`, its pane is kept, and the error says to
  attach to *that task's pane* and finish the login. Usage limits fail with `agent_rate_limited` and
  the reset text (LOOM-109). Neither is remembered against the target: the next status read still
  says `logged_in`.
- **Claude Code's pane is not always at a login step** when that happens: after `Please run /login`
  or an expired token it sits at its prompt with an error, and the person has to know to type
  `/login`.

## What this adds

1. **Richer status from the same probe.** The auth check also yields, from an allow-list of fields:
   - Claude Code (`claude auth status`, JSON): `authMethod` (`claude.ai`, `api_key`, `oauth_token`,
     `third_party`, `none`), `subscriptionType` (`max`, `pro`, …) and `loginExpiresAt`.
   - Codex (`codex login status`, text): the method word after "Logged in using" (`chatgpt`,
     `api_key`, `access_token`).

   Stored as `auth_method`, `auth_plan`, `auth_expires_at` on `target_agents`. Every value is
   re-checked against `^[a-z0-9][a-z0-9._-]{0,31}$` (lower-cased) and dropped otherwise, so a CLI that
   changes its output can't put free text there. `email`, `orgId`, `orgName`, key fragments
   (`codex login status` prints part of an API key) are never parsed.
2. **What turns saw.** A turn that hits a sign-in screen records `sign_in_problem`
   (`expired` | `invalid_credentials` | `signed_out`, a fixed word chosen from which marker matched,
   never the pane line) with its time; a usage limit records `limited_at` and the reset text the
   detector already extracts. Both are cleared by the next turn of that agent on that target that
   finishes normally, each only if it was seen before that turn started (a concurrent turn's newer
   observation is kept; one conditional `UPDATE`); the problem is also cleared when a probe finds the
   sign-in completed (4). Probes never overwrite these columns.
3. **Prepared sign-in.** `Router.PrepareSignIn(target, agent type)`:
   - probes the agent; not installed is an error (the install offer is LOOM-71's);
   - already `logged_in` (and no turn-observed problem): returns the status, opens nothing (unless
     `restart`);
   - otherwise opens a tmux session `loomux-signin-<agent type>` on the instance's socket on that
     target, in the target user's home, running the CLI's own sign-in command through the probed
     absolute path: `claude auth login`, `codex login --device-auth`. When that command exits the
     session drops to the user's shell (`exec "${SHELL:-sh}" -l`), so a failed or cancelled login
     can be retried by hand in the same attach;
   - creates that session **80x24**, not the 220x50 agents get (LOOM-317). Attaching from a
     narrower terminal shrinks a pane and tmux pushes the lines that no longer fit off the top —
     which is where Claude Code's ~465-character OAuth URL is. A pane at least as wide as the
     client only grows on attach, so the URL stays on screen from any terminal at least 80 columns
     wide; 80x24 still fits it wrapped. A terminal narrower than 80 columns still shrinks the pane
     and can push the URL into scrollback: `login_url` and the capture command cover that case;
   - reads the login URL back from the session's visible pane (`capture-pane -p -J`, polled for a
     few seconds while the CLI prints it) and returns it as `login_url`, so it can be opened or
     copied without attaching at all (LOOM-317). Only an https URL matching one of the agent
     type's `LoginURLs` is taken: fixed adapter configuration naming the exact host, path and the
     flow's required query parameters (Claude Code: `/cai/oauth/authorize` on `claude.com` and
     `/oauth/authorize` on `platform.claude.com`, `claude.ai`, `console.anthropic.com`, each with
     `client_id`, `response_type`, `code_challenge` and `state`; Codex: `auth.openai.com`'s
     `/codex/device`), at most 4096 characters, and only once two captures in a row show the same
     URL, so one still being printed isn't returned. Documentation and other links, however long
     or on the same host, never match; two different matches are ambiguous and give none; when
     unsure no URL is returned (the capture command is the fallback). The capture runs after the
     per-agent sign-in lock is released, so its wait never holds up a close or a dispatch, and a
     reused session waits like a new one when it was opened moments ago (a dispatch may have just
     opened it). Never the rest of the pane, and never stored or logged; the returned URL is a
     copy, so the rest of the capture isn't kept alive through it;
   - records the session and its start time on the `target_agents` row and returns the attach
     command (`tmux -L <socket> attach -t <session>`) plus the same `attach_commands` list
     attach-info gives (ssh form for SSH targets, plugin forms for machines), and the
     `capture_command` that prints the whole pane again.

   It is idempotent: a sign-in session already open is returned as is (`reused: true`), so two
   clients, or a client and a dispatch, never kill each other's half-done login. `restart: true`
   kills it and opens a fresh one, and so does a call that finds one Loomux has no record of or
   one older than 22 h (the orphan sweep would take it within the next two hourly passes, and the
   API stops reporting it at 24 h). One lock per (target, agent type) keeps two callers from both
   creating it.

   Loomux never types into the sign-in session, never completes the browser or device flow and
   never sees a credential: the person does all of it by attaching. It reads the pane only for
   the login URL, above — never automatically pastes, and never sends keys.

   **Owner decision, 2026-11-29 (LOOM-317):** this reverses LOOM-316's "never captures its pane".
   Loomux may capture the sign-in pane **for the login URL only**: the URL is returned in the
   sign-in answer and is **never stored or logged**, and nothing else from the pane is kept,
   stored or logged.
4. **Cleanup.** The sign-in is done, and its session killed and forgotten, when:
   - a probe (any: pre-launch, periodic, on demand) finds the agent `logged_in` where the previous
     probe had not, with a sign-in session recorded (the person signed in there); or
   - a turn of that agent on that target that started after the session was opened finishes
     normally (which covers the case where the CLI's own check said `logged_in` all along, an
     expired token the check doesn't see).

   Both re-read the record under the per-(target, agent type) lock first and leave a session that
   was restarted meanwhile alone: it is the person's new attempt. A probe that keeps saying
   `logged_in` doesn't close a session opened with `restart` (signing in to another account): only
   a turn that started after it was opened and finished normally, `DELETE …/sign-in` or the sweep
   does. An abandoned session is a `loomux-` session no task owns, so the existing orphan sweep
   (LOOM-93) kills it after 24 h; the API stops reporting a recorded session older than that.
5. **The dispatch gate.** `launchAgent` already probes right before a fresh launch. When that probe
   says `logged_out`, and the launch would inject none of the agent type's own credential variables
   from the vault (`ANTHROPIC_API_KEY`, `ANTHROPIC_AUTH_TOKEN`, `CLAUDE_CODE_OAUTH_TOKEN` for Claude
   Code; none for Codex), it does not launch an agent that can only stop at a sign-in screen. It
   prepares the sign-in and fails the dispatch at once with `login_required`: the message names the
   target, the attach command for the sign-in session, and, where there is one, the vault-key
   alternative. No task row, no workspace pane.

   Checked 2026-11-20 against the CLIs themselves, in a throwaway `HOME`:
   - Claude Code 2.1.329 reads as `"loggedIn": true` with an `ANTHROPIC_API_KEY` or
     `CLAUDE_CODE_OAUTH_TOKEN` in its environment, an `env` key or `apiKeyHelper` in
     `~/.claude/settings.json`, or Bedrock (`authMethod` `api_key`, `oauth_token`, `api_key_helper`,
     `third_party`), so only vault-injected keys need the exception.
   - Codex 0.163.0 with only `OPENAI_API_KEY` in its environment says `Not logged in` and its TUI
     opens at "Sign in with ChatGPT": the environment doesn't sign it in, so no vault key is an
     exception for Codex either (an API key goes to `codex login --with-api-key`, which a person can
     run in the sign-in session's shell). The LOOM-71 install offer's Codex login step said "or
     store an OPENAI_API_KEY credential"; it now says this instead.

   A turn that still reaches a sign-in screen (the token expired since the probe, an API key was
   rejected) fails as today, records the problem (2), and also prepares the sign-in session, whose
   attach command the error now gives first; the task's own pane is kept as before.

## API

All behind the existing session auth. Additive only (API v1).

- `GET /api/v1/targets/{id}/agents` and `POST /api/v1/targets/{id}/probe` (existing): each agent
  entry gains `auth`, omitted for an agent type whose CLI has no auth check or that isn't
  installed:

  ```json
  {
    "agent_type": "claude-code", "available": true, "version": "2.1.329 (Claude Code)",
    "auth_status": "logged_in", "checked_at": "2026-11-20T10:00:00Z",
    "auth": {
      "state": "logged_in | logged_out | expired | rate_limited | unknown",
      "method": "claude.ai", "plan": "max", "expires_at": "2026-12-11T01:04:18Z",
      "problem": {"kind": "expired", "observed_at": "…"},
      "rate_limit": {"observed_at": "…", "resets": "5pm (Europe/Berlin)"},
      "sign_in": {
        "tmux_session": "loomux-signin-claude-code", "started_at": "…",
        "attach_command": "tmux -L loomux attach -t loomux-signin-claude-code",
        "attach_commands": [{"via": "ssh", "command": "ssh dev@jet01 -t 'tmux …'", "argv": ["…"]}],
        "capture_command": "tmux -L loomux capture-pane -p -J -S - -t loomux-signin-claude-code",
        "login_url": "https://claude.ai/oauth/authorize?code=true&…"
      }
    }
  }
  ```

  `state` is the one word a client shows: `logged_out` from the probe wins; then a turn-observed
  problem (`expired` for `expired`/`invalid_credentials`, else `logged_out`); then `expires_at` in
  the past (`expired`); then a recorded usage limit (`rate_limited`); then the probe's
  `logged_in`/`unknown`. `auth_status` keeps its LOOM-86 meaning (what the CLI itself said).
  `capture_command` prints the whole pane, scrollback included, on the target: where a person reads
  the login URL back if their terminal is too narrow. `login_url` is present only in the answer to
  the sign-in call below, read from the visible pane at that moment; it is not stored, so the list
  and probe answers never carry it.
- `POST /api/v1/targets/{id}/agents/{agent_type}/sign-in`, body optional `{"restart": true}` →
  `200 {"agent": <the entry above>, "opened": bool, "reused": bool}`, the entry's `sign_in` carrying
  `login_url`. `404` unknown target or agent type, `409 agent_unavailable` CLI not installed, `422`
  agent type has no sign-in command, `502 target_unreachable`.
- `DELETE /api/v1/targets/{id}/agents/{agent_type}/sign-in` → `204`, also when none is open.
- Fresh status: `POST /api/v1/targets/{id}/probe` (existing) re-runs every agent's auth check.

## CLI

`loomuxd agents` is a small client of the API above (it never opens the database: `app.Build`
starts the server's sweepers and plugins, which a second process must not run). It reads
`LOOMUX_URL` (default `http://127.0.0.1:8080`) and `LOOMUX_TOKEN` (a session token from
`POST /api/v1/login`):

```sh
loomuxd agents status [-target NAME|ID] [-refresh]     # table: target, agent, state, method, plan, expires, checked
loomuxd agents sign-in -target NAME|ID -agent TYPE [-restart] [-wait DURATION]
loomuxd agents sign-in -close -target NAME|ID -agent TYPE
```

`sign-in` prints the login URL, the attach command(s), the capture command above and "the code won't
echo as you type it: paste it once, then press Enter"; `status` prints the same hint under an open
sign-in. Then it waits (default 3m, `-wait 0` doesn't) by re-probing the agent, and reports the
change the hidden code input otherwise hides: signed in, still waiting, or failed (a problem the
agent reports, an expired sign-in, or the session closing while still signed out) (LOOM-317).
Only a change from the state the sign-in call answered with counts: a problem or an expiry that was
already recorded when the sign-in opened (often the reason for it) isn't a failure until it is seen
again later, and an agent already signed in (a `-restart` to switch accounts) is not reported
signed in, since Loomux can't tell when the new login finishes; it says so instead. "Signed in"
needs no problem and the API's derived `auth.state` `logged_in`, or `rate_limited` with the CLI's
own `auth_status` `logged_in` (a usage limit recorded earlier outranks logged_in in the derived
state but is still a signed-in agent), checked after expiry and problems, so a CLI that still says
logged in on an expired sign-in isn't reported signed in. The wait is a
deadline: no sleep or probe outlasts it.

The TUI client (`loomux`, its own repo) and the web client can show the same `login_url`,
`capture_command` and hint from these fields; nothing else about the client changes.

## Security

- **No secrets in status output.** Stored and returned: enums, allow-listed short words, a parsed
  timestamp, the usage-limit reset text the detector already stores on tasks, tmux session names,
  attach and capture commands (socket, session, user@host, port: what attach-info already returns),
  and — in the sign-in answer alone, never stored — the login URL the CLI printed (LOOM-317). The
  URL carries the flow's state and PKCE challenge, which without the browser sign-in are not a
  credential. Never: the auth check's raw output, email, organisation, account IDs, key fragments,
  the rest of the sign-in pane, device codes. The URL is not logged.
- **Loomux never signs in.** No `send-keys`, no paste. Its only pane read is the login-URL capture
  on the sign-in call (LOOM-317), which keeps one URL on the agent's login hosts and discards
  everything else. The
  command it runs is fixed adapter configuration; neither the routing model nor an API caller
  supplies or alters it (the agent type is looked up, never interpolated: the session name is the
  agent type reduced to `[a-z0-9-]`).
- **Credentials land where the agents read them.** The session runs as the target's user on the
  same tmux server as the agents, so `~/.claude/.credentials.json` / `~/.codex/auth.json` are the
  ones the next launch uses; nothing is copied to or through Loomux.
- **The trailing shell** gives the person attaching nothing they don't already have: attaching
  needs SSH (or the plugin's exec) to that target as that user.

## Out of scope / follow-ups

- Showing a device code (Codex's `codex login --device-auth` prints one beside its URL) in the web
  UI: only the URL is captured, not the code, which stays in the pane. The web UI can show the
  `login_url` and `capture_command` fields (LOOM-317); that is a web-repo change.
- Routing around a signed-out agent (the routing snapshot could mark it, like an unhealthy target).
- The account's email in status, if the user wants it for telling accounts apart: a decision, since
  LOOM-86 settled "never stored".
- `loomux agents …` in the TUI repo.
