# messaging

Standard-library-only outbound policy primitives. Install with
`go get github.com/kelchy/go-lib/messaging@v0.1.0`.

```go
package main

import (
    "context"
    "fmt"
    "time"
    "github.com/kelchy/go-lib/messaging"
)

func main() {
    ctx := context.Background()
    consent := &messaging.MemoryConsentStore{}
    _ = consent.RecordConsent(ctx, "recipient", messaging.Consent{At: time.Now()})
    gate := &messaging.Gate{
        Consent: consent, OptOut: &messaging.MemoryOptOutStore{},
        TurnWindow: 5*time.Minute,
        Hours: messaging.QuietHours{Start: 0, End: 24, Resume: 0,
            Location: func(string) (*time.Location, bool) { return time.UTC, true }},
    }
    fmt.Println(gate.Decide(ctx, "recipient", "Hello").Send)
}
```

`ConsentStore` and `OptOutStore` allow durable host implementations. Their memory
implementations have concurrent-safe zero values. `Consent` stores time, source
and text. Opt-out recording replaces its timestamp; clearing also clears the
acknowledgement claim. Claims are atomic per recipient and opt-out timestamp.

Configure both stores, a positive `TurnWindow`, and all quiet hours explicitly:
`0 <= Start <= Resume < End <= 24`. Midnight is valid. `Location` resolves a
recipient's zone; missing or unknown zones hold outreach indefinitely.
`Clock` defaults to `time.Now`; `IsAck` has no default classifier.

`WithSendKind` and `SendKindFrom` carry `Outreach`, `CaseUpdate`, `Reply` or `Ack`.
Untagged and unrecognised kinds follow outreach rules. Consent is required unless
a valid person-turn reply or opt-out acknowledgement applies. `CaseUpdate` and
`Reply` bypass quiet hours after consent; only a matching, nonfuture person turn
within `TurnWindow`, at or after any opt-out, bypasses consent and opt-out.
`WithPersonTurn`, `PersonTurnFrom` and `WithoutPersonTurn` manage this authority
without discarding cancellation, deadlines or other context values.

Opt-out blocks other sends. An `Ack` classified by `IsAck` may be sent once from
the opt-out instant through `OptOutAckWindow` (five minutes), inclusively.
`Decide` consumes the claim even if delivery fails: call it immediately before
sending. Store and configuration errors fail closed. `Decision` separates send,
block and hold; `Held` with a zero `HoldUntil` means an unknown zone, while quiet
hours resume at the next configured local `Resume` hour. `BlockedError` preserves
its cause through `Unwrap`; `HeldError` carries a resume instant and reason.

`MessageDraft` identifies one immutable message. `CheckMessageConsent` requires
explicit approval matching the complete pending snapshot and a successful
opt-out lookup. Empty IDs, blank text and empty or padded recipients fail closed.
The host owns expiry, invalidation, serialization and atomic single-use claims;
this read-only check cannot prevent replay or replace `Gate`. Opt-out must
invalidate pending drafts, and opt-in must require a fresh ID and approval.

Transports, sender wrappers, inbound receivers and persistence are host-owned.
