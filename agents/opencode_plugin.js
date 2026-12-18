// Loomux completion plugin for opencode (LOOM-301). Loomux writes this
// file before each opencode launch (agents/opencode.go) into the private
// marker directory, and points that one process at it with
// OPENCODE_CONFIG_CONTENT. Edits here are overwritten by the next launch.
//
// opencode has no Stop hook, so the completion marker comes from here:
// when the session Loomux talks to finishes a turn, the turn's last
// assistant text is saved beside $LOOMUX_MARKER_PATH (as JSON, under
// "last_assistant_message") and then the marker is created, the same
// contract as the claude-code and codex hooks. It does nothing when
// LOOMUX_MARKER_PATH is unset.
//
// A turn has finished when the top-level session it was sent to ends its
// execution (session.execution.succeeded, .failed or .interrupted) with
// none of its subagents still running: a subagent's result wakes the
// session again, and its next end is the real one. Subagent sessions'
// own ends never count, nor do those of another top-level session a
// person opened in the same TUI; a person's message to that one makes
// it the session the turn belongs to (Loomux types its next message
// into whichever session the TUI shows). See createTracker.
//
// opencode 2.x plugin API: a default export with an id and setup(ctx);
// ctx.event.subscribe() yields { type, data } events.
import { closeSync, mkdirSync, openSync, renameSync, writeFileSync } from "node:fs";
import { dirname } from "node:path";

const ENDS = {
  "session.execution.succeeded": "succeeded",
  "session.execution.failed": "failed",
  "session.execution.interrupted": "interrupted",
};

// createTracker holds the turn state and calls signal(sessionID, outcome,
// lastText) when a turn is over. Its handler is async; feed it events
// one at a time, in order. Exported for Loomux's own tests.
//
// The turn belongs to the active session: the top-level session that
// last received a person's (or Loomux's) message. Only its end counts;
// until one has, any top-level session's does. A session is a subagent
// if its session.created event names a parent or, for one first seen
// without that event, if lookupSession(sessionID) does. A failed lookup
// isn't remembered: the next event asks again.
//
// The active session ending while subagents it started still run is
// held: opencode wakes it with their results, and its next end is the
// one that counts. When its last subagent finishes, the held end counts
// after graceMs unless it is woken (or another subagent starts) first.
// Before holding, subagents that lookupSession says are idle are dropped
// (an end event this plugin missed). A subagent that really runs on
// holds the turn: Loomux's own turn bounds end it.
export function createTracker(signal, opts = {}) {
  const lookupSession = opts.lookupSession || (async () => undefined);
  const graceMs = opts.graceMs ?? 10000;
  const setTimer = opts.setTimer || setTimeout;
  const clearTimer = opts.clearTimer || clearTimeout;
  const parentOf = new Map(); // subagent session -> its parent
  const roots = new Set(); // sessions known to be top-level
  const running = new Map(); // subagent session executing now -> its top-level session
  const lastText = new Map(); // top-level session -> its turn's last text
  const held = new Map(); // top-level session -> { outcome, timer }
  let active; // the top-level session the turn belongs to

  // place reports whether id is a subagent, learning its parent.
  async function place(id) {
    if (parentOf.has(id)) return true;
    if (roots.has(id)) return false;
    let info;
    try {
      info = await lookupSession(id);
    } catch {}
    if (info && info.parentID) {
      parentOf.set(id, info.parentID);
      return true;
    }
    if (info) roots.add(id);
    return false; // unplaced: top-level for now, asked again next time
  }
  function rootOf(id) {
    for (let i = 0; i < 64 && parentOf.has(id); i++) id = parentOf.get(id);
    return id;
  }
  function runningUnder(root) {
    let n = 0;
    for (const r of running.values()) if (r === root) n++;
    return n;
  }
  function stopTimer(h) {
    if (h && h.timer !== undefined) {
      clearTimer(h.timer);
      h.timer = undefined;
    }
  }
  function release(id) {
    stopTimer(held.get(id));
    held.delete(id);
  }
  function finish(id, outcome) {
    release(id);
    const text = lastText.get(id) || "";
    lastText.delete(id);
    signal(id, outcome, text);
  }
  function armGrace(root) {
    const h = held.get(root);
    if (!h || h.timer !== undefined || runningUnder(root) > 0) return;
    h.timer = setTimer(() => {
      h.timer = undefined;
      if (held.get(root) !== h) return;
      if (active !== undefined && root !== active) held.delete(root); // the turn moved on
      else if (runningUnder(root) === 0) finish(root, h.outcome);
    }, graceMs);
  }
  // pruneIdle drops subagents of root that opencode says aren't busy.
  async function pruneIdle(root) {
    for (const [id, r] of [...running]) {
      if (r !== root) continue;
      let info;
      try {
        info = await lookupSession(id);
      } catch {}
      const t = info && info.time;
      if (t && typeof t.busy === "number" && typeof t.idle === "number" && t.idle >= t.busy) running.delete(id);
    }
  }

  return async function handle(event) {
    const type = event && event.type;
    const data = (event && event.data) || {};
    const id = data.sessionID;
    if (typeof type !== "string" || typeof id !== "string") return;
    if (type === "session.created") {
      if (data.parentID) parentOf.set(id, data.parentID);
      else roots.add(id);
      return;
    }
    if (type === "session.inbox.enqueued") {
      if (data.item && data.item.type === "user" && !(await place(id))) active = id;
      return;
    }
    const outcome = ENDS[type];
    if (type !== "session.execution.started" && type !== "session.text.ended" && !outcome) return;
    const child = await place(id);
    if (type === "session.execution.started") {
      if (child) {
        const root = rootOf(id);
        running.set(id, root);
        stopTimer(held.get(root)); // more work: wait for it too
      } else {
        release(id); // woken again: its next end is the one that counts
        if (!lastText.has(id)) lastText.set(id, "");
      }
      return;
    }
    if (type === "session.text.ended") {
      if (!child && typeof data.text === "string" && data.text.trim() !== "") lastText.set(id, data.text);
      return;
    }
    if (child) {
      const root = running.get(id) || rootOf(id);
      running.delete(id);
      armGrace(root);
      return;
    }
    // Another top-level session than the one the turn belongs to (a
    // person's, opened in the same TUI) doesn't end it.
    if (active !== undefined && id !== active) {
      lastText.delete(id);
      return;
    }
    // An interrupt (a person's Escape, a rejected permission) hands
    // control back now.
    if (outcome !== "interrupted" && runningUnder(id) > 0) await pruneIdle(id);
    if (outcome !== "interrupted" && runningUnder(id) > 0) {
      release(id);
      held.set(id, { outcome, timer: undefined });
      return;
    }
    finish(id, outcome);
  };
}

// writeMarker saves the payload, then creates the marker: whoever sees
// the marker sees the finished payload. A payload that can't be saved
// still leaves the marker.
export function writeMarker(marker, sessionID, outcome, text) {
  try {
    mkdirSync(dirname(marker), { recursive: true, mode: 0o700 });
  } catch {}
  try {
    const tmp = marker + ".reply.tmp";
    writeFileSync(tmp, JSON.stringify({ last_assistant_message: text, outcome, session_id: sessionID }), { mode: 0o600 });
    renameSync(tmp, marker + ".reply");
  } catch {}
  try {
    closeSync(openSync(marker, "a", 0o600));
  } catch {}
}

export default {
  id: "loomux-completion",
  async setup(ctx) {
    const marker = process.env.LOOMUX_MARKER_PATH;
    if (!marker) return;
    const handle = createTracker((id, outcome, text) => writeMarker(marker, id, outcome, text), {
      // Bounded: events wait on it, in order. Undefined on a timeout.
      lookupSession: (sessionID) =>
        Promise.race([
          Promise.resolve(ctx.session.get({ sessionID })),
          new Promise((resolve) => setTimeout(resolve, 5000).unref?.()),
        ]),
    });
    (async () => {
      for await (const event of ctx.event.subscribe({})) {
        try {
          await handle(event);
        } catch {}
      }
    })().catch(() => {});
  },
};
