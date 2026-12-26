---
worth: later
where: pool.go:flushAccumulators
added: 2026-12-26
---
# Wait reports success after Close dropped a partial batch

When `Close` gets a context that is already canceled, or one that expires while a batch waits for room,
`flushAccumulators` leaves the unsent items behind. `Close` returns the context error, closes the channels
and the workers exit normally. A consumer calling `Wait` with its own live context then gets nil.

Repro: pool of one worker with the default batch size, submit one item, `Close` with a canceled context,
`Wait(context.Background())`. Close returns `context canceled`, Wait returns nil, 0 items are processed.

Fix: keep the flush error on the pool and join it in `waitWorkers`. A timeout that happens only while
waiting for workers has to stay local to that call. Deferred because it changes what `Wait` returns.
Surfaced reviewing PR #26.
