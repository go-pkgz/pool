---
worth: later
where: pool.go:workerProc
added: 2026-12-26
---
# worker completion callback runs or not by chance after another worker fails

Without `WithContinueOnError`, one worker fails while another finishes its last item after `Close` has
closed the channels. The surviving worker's select then has a canceled context and two closed channels
ready. Taking the context skips `WithWorkerCompleteFn`. Draining the channels passes `callerCtx.Err()`,
which is nil, and runs the callback with an already canceled context.

A probe with two workers ran the callback in 176 of 400 tries. The README says it isn't called after an
error or cancellation.

Fix: check the worker context when deciding on the worker callback, and keep the separate `callerCtx`
check for the pool callback. The `callerCtx` check at the end of `workerProc` is deliberate, it reports the
caller's cancellation without blaming a peer's failure. Surfaced reviewing PR #26.
