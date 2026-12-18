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
// A turn has finished when a top-level session's execution ends
// (session.execution.succeeded, .failed or .interrupted) while none of
// its subagent sessions is still running: a subagent's result wakes the
// parent session again, and the parent's next end is the real one.
// Subagent sessions' own ends never count. Any top-level session counts,
// not only the first: a person attached to the pane may start another,
// and Loomux's next message goes to whichever one the TUI shows (as with
// the other agents, whose hooks fire for every turn in the pane).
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
// lookupParent(sessionID) asks opencode for a session's parent, for a
// session first seen without its session.created event (one that
// existed before this plugin subscribed); a session it can't place is
// taken to be top-level. A top-level session whose end was held back
// for a running subagent ends once every subagent has finished, if it
// hasn't started again within graceMs: opencode wakes it with the
// subagent's result, so normally its next end is the one that counts.
export function createTracker(signal, opts = {}) {
  const lookupParent = opts.lookupParent || (async () => undefined);
  const graceMs = opts.graceMs ?? 10000;
  const setTimer = opts.setTimer || setTimeout;
  const clearTimer = opts.clearTimer || clearTimeout;
  const children = new Set(); // sessions that have a parent: subagents
  const roots = new Set(); // sessions known to be top-level
  const running = new Set(); // subagent sessions executing now
  const lastText = new Map(); // top-level session -> its turn's last text
  const held = new Map(); // top-level session -> { outcome, timer } held for subagents

  async function isChild(id) {
    if (children.has(id)) return true;
    if (roots.has(id)) return false;
    let parent;
    try {
      parent = await lookupParent(id);
    } catch {}
    if (parent) {
      children.add(id);
      return true;
    }
    roots.add(id);
    return false;
  }
  function release(id) {
    const h = held.get(id);
    if (!h) return;
    if (h.timer !== undefined) clearTimer(h.timer);
    held.delete(id);
  }
  function finish(id, outcome) {
    release(id);
    const text = lastText.get(id) || "";
    lastText.delete(id);
    signal(id, outcome, text);
  }

  return async function handle(event) {
    const type = event && event.type;
    const data = (event && event.data) || {};
    const id = data.sessionID;
    if (typeof type !== "string" || typeof id !== "string") return;
    if (type === "session.created") {
      if (data.parentID) children.add(id);
      else roots.add(id);
      return;
    }
    const outcome = ENDS[type];
    if (type !== "session.execution.started" && type !== "session.text.ended" && !outcome) return;
    const child = await isChild(id);
    if (type === "session.execution.started") {
      if (child) running.add(id);
      else {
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
      running.delete(id);
      if (running.size === 0) {
        for (const [root, h] of held) {
          if (h.timer === undefined) h.timer = setTimer(() => finish(root, h.outcome), graceMs);
        }
      }
      return;
    }
    // A subagent still running will wake this session again with its
    // result. An interrupt (a person's Escape, a rejected permission)
    // hands control back now.
    if (outcome !== "interrupted" && running.size > 0) {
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
      // Bounded: events wait on it, in order.
      lookupParent: (sessionID) =>
        Promise.race([
          Promise.resolve(ctx.session.get({ sessionID })).then((info) => info && info.parentID),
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
