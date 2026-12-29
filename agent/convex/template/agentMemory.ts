import { internalMutation, internalQuery } from "./_generated/server";
import { v } from "convex/values";

// Agent session memory for github.com/kelchy/go-lib/agent/convex.
//
// Internal functions: only a deploy/admin key can call them, so
// session history is not readable or writable by anyone who merely
// knows the deployment URL. The Go side sends the key from
// CONVEX_DEPLOY_KEY.
//
// Messages are append-only, one document each. Save has two modes:
// - "append": insert messages whose hash is not stored yet, after the
//   current tail. Two instances appending concurrently both keep
//   their turns (order is save order). The Go adapter reconciles a
//   save that has no loaded snapshot against the stored history
//   before appending, so a retried save inserts nothing twice even
//   after a concurrent append.
// - "replace": rewrite the whole history (compaction, clear), but
//   only if the stored history still matches expectedCount and
//   expectedLastHash; otherwise return { status: "conflict" } and
//   change nothing, rather than overwriting another instance's turns.

const storedMessage = v.object({
  hash: v.string(),
  message: v.string(),
});

export const load = internalQuery({
  args: { sessionId: v.string() },
  returns: v.array(storedMessage),
  handler: async (ctx, args) => {
    const rows = await ctx.db
      .query("agentMessages")
      .withIndex("by_session_seq", (q) => q.eq("sessionId", args.sessionId))
      .order("asc")
      .collect();
    return rows.map((row) => ({ hash: row.hash, message: row.message }));
  },
});

export const save = internalMutation({
  args: {
    sessionId: v.string(),
    mode: v.union(v.literal("append"), v.literal("replace")),
    messages: v.array(storedMessage),
    expectedCount: v.optional(v.number()),
    expectedLastHash: v.optional(v.string()),
  },
  returns: v.object({ status: v.string(), count: v.number() }),
  handler: async (ctx, args) => {
    const rows = await ctx.db
      .query("agentMessages")
      .withIndex("by_session_seq", (q) => q.eq("sessionId", args.sessionId))
      .order("asc")
      .collect();

    if (args.mode === "replace") {
      const lastHash = rows.length === 0 ? "" : rows[rows.length - 1].hash;
      if (
        rows.length !== (args.expectedCount ?? 0) ||
        lastHash !== (args.expectedLastHash ?? "")
      ) {
        return { status: "conflict", count: rows.length };
      }
      for (const row of rows) {
        await ctx.db.delete(row._id);
      }
      let seq = 0;
      for (const message of args.messages) {
        await ctx.db.insert("agentMessages", {
          sessionId: args.sessionId,
          seq: seq++,
          hash: message.hash,
          message: message.message,
        });
      }
      return { status: "ok", count: args.messages.length };
    }

    const stored = new Set(rows.map((row) => row.hash));
    let seq = rows.length === 0 ? 0 : rows[rows.length - 1].seq + 1;
    let count = rows.length;
    for (const message of args.messages) {
      if (stored.has(message.hash)) {
        continue; // already stored: retried save, or shared prefix
      }
      await ctx.db.insert("agentMessages", {
        sessionId: args.sessionId,
        seq: seq++,
        hash: message.hash,
        message: message.message,
      });
      stored.add(message.hash);
      count++;
    }
    return { status: "ok", count };
  },
});
