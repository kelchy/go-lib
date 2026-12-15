import { defineSchema, defineTable } from "convex/server";
import { v } from "convex/values";

// Agent session memory for github.com/kelchy/go-lib/agent/convex.
// One document per message, append-only: seq orders a session's
// history, hash is the message's hash-chain identity (deduplication
// and optimistic concurrency, see agentMemory.ts).
//
// If your project already has a schema, copy the agentMessages table
// into it instead of replacing the file.
export default defineSchema({
  agentMessages: defineTable({
    sessionId: v.string(),
    seq: v.number(),
    hash: v.string(),
    message: v.string(), // one agent.Message as JSON
  })
    .index("by_session_seq", ["sessionId", "seq"])
    .index("by_session_hash", ["sessionId", "hash"]),
});
