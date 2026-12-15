# Convex-backed agent memory

`agent/convex` (package `agentconvex`) is an `agent.Memory` stored in
Convex, so session history survives restarts and is shared across
agent instances. The in-memory store (`agent.NewInMemoryMemory()`)
only works inside one process.

It is a package inside the agent module, following the `agent/mcp`
precedent: importing it is opt-in, but the `convex` module enters the
agent module graph for all agent consumers (compiled only when this
package is imported).

## Setup: extract, deploy, env, one line

The Convex schema and functions are prepped in go-lib and embedded in
this package (`template/schema.ts`, `template/agentMemory.ts`).

1. Extract them into your project's `convex/` directory. Either run
   the example once:

   ```
   go run github.com/kelchy/go-lib/agent/convex/example@v0.1.9 -write-template ./convex
   ```

   The `@v0.1.9` suffix (available from the agent v0.1.9 release)
   makes the command work in a fresh project that does not require
   the agent module yet.

   or call `agentconvex.WriteTemplate("./convex")` from your own code,
   or copy the two files from the repository. `WriteTemplate` refuses
   to overwrite existing files: if you already have a `schema.ts`,
   merge the `agentMessages` table into it by hand (the template
   shows the table definition).

2. Deploy: `npx convex deploy`. This step needs your project's
   Convex CLI and auth; it cannot be automated from go-lib.

3. Set the environment:

   ```
   CONVEX_URL=https://<deployment>.convex.cloud
   CONVEX_DEPLOY_KEY=<deploy key>
   ```

   The template functions are *internal* Convex functions, so only a
   deploy/admin key can call them; session history is not readable or
   writable by anyone who merely knows the deployment URL.

4. Add one line:

   ```go
   import agentconvex "github.com/kelchy/go-lib/agent/convex"

   harness, e := agent.New(model,
           agent.WithMemory(agentconvex.FromEnv()),
   )
   ```

   `FromEnv` is lazy: it reads the environment and pings the
   deployment on first `Load`/`Save`, and configuration errors
   (missing `CONVEX_URL`, unreachable deployment) surface as that
   call's error, so the one line needs no error handling of its own.
   Verify: run one `RunSession` turn, then check the Convex
   dashboard — an `agentMessages` table with one document per message
   for your session ID. Start a second instance (or restart) and run
   another turn in the same session: it loads the stored history
   instead of starting empty. If the first call errors, the message
   names the cause (missing `CONVEX_URL`, unreachable deployment, or
   a deploy key the internal functions reject).

   For explicit, eager construction use
   `agentconvex.New(ctx, url, agentconvex.WithDeployKey(key))`, which
   returns the error up front. Options also cover a user JWT
   (`WithAuthToken`, for public functions that check identity), an
   existing convex client (`WithClient`), renamed functions
   (`WithFunctions`), HTTP client and timeout.

## Concurrency semantics

Messages are stored append-only, one Convex document per message,
keyed by a hash chain (each message's identity hashes its content
with its predecessor, so identical messages at different positions
stay distinct and a retried save reproduces the same identities).

- A `Save` that extends the history this `Memory` last loaded sends
  only the new tail. If another instance appended in the meantime,
  the tail is appended after theirs: no turn is lost, and order is
  save order. Two instances answering the same session concurrently
  therefore interleave whole turns rather than overwriting each
  other.
- A `Save` that rewrites history (after compaction, an edit, or
  clearing the session) replaces it only if the stored history still
  matches what was loaded. If another instance changed it meanwhile,
  `Save` returns a conflict error and changes nothing; reload and
  retry rather than silently overwriting their turns.
- Retrying a `Save` is idempotent, including after another instance
  appended concurrently: a `Save` with no loaded snapshot (a retry
  after a successful `Save`, or direct use without a prior `Load`;
  the harness always loads first in `RunSession`) first reconciles
  against the stored history and appends only messages not already
  stored, counting identical repeats rather than collapsing them.
  Saving the full stored history back therefore inserts nothing
  twice, even though a concurrently appended tail is hash-chained
  from the older base.
- That no-snapshot `Save` is still an append-merge, not a replace:
  it never deletes stored messages. If another instance has since
  compacted that session, saving a pre-compaction history can
  resurrect pre-compaction messages; load first if that matters.

There is no TTL or automatic cleanup: sessions accumulate until the
project deletes them (a `Save` with an empty history after a `Load`
clears one session).

## Logging

Uppercase `AGENT_CONVEX_*` scopes through the log module, on top of
the harness's `agent.memory.load` / `agent.memory.save` spans when an
observer is plugged in.
