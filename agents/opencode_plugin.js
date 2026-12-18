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
// Subagent sessions' own ends never count.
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
// lastText) when a turn is over. Exported for Loomux's own tests.
export function createTracker(signal) {
  const children = new Set(); // sessions that have a parent: subagents
  const running = new Set(); // subagent sessions executing now
  const lastText = new Map(); // top-level session -> its turn's last text
  return function handle(event) {
    const type = event && event.type;
    const data = (event && event.data) || {};
    const id = data.sessionID;
    if (typeof type !== "string" || typeof id !== "string") return;
    if (type === "session.created") {
      if (data.parentID) children.add(id);
      return;
    }
    if (type === "session.execution.started") {
      if (children.has(id)) running.add(id);
      else if (!lastText.has(id)) lastText.set(id, "");
      return;
    }
    if (type === "session.text.ended") {
      if (!children.has(id) && typeof data.text === "string" && data.text.trim() !== "") lastText.set(id, data.text);
      return;
    }
    const outcome = ENDS[type];
    if (!outcome) return;
    if (children.has(id)) {
      running.delete(id);
      return;
    }
    // A subagent still running will wake this session again with its
    // result. An interrupt (a person's Escape, a rejected permission)
    // hands control back now.
    if (outcome !== "interrupted" && running.size > 0) return;
    const text = lastText.get(id) || "";
    lastText.delete(id);
    signal(id, outcome, text);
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
    const handle = createTracker((id, outcome, text) => writeMarker(marker, id, outcome, text));
    (async () => {
      for await (const event of ctx.event.subscribe({})) {
        try {
          handle(event);
        } catch {}
      }
    })().catch(() => {});
  },
};
