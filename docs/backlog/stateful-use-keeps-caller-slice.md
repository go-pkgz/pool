---
worth: later
where: pool.go:Use
added: 2026-12-26
---
# changing a middleware slice after Use affects a stateful pool

With `NewStateful`, `Use` keeps the caller's variadic slice and reads it when the worker maker runs. Calling
`Use(stack...)` with A, setting `stack[0]` to B and calling `Use(stack...)` again before `Go` runs B twice.
A stateless pool wraps right away and runs B, then A.

Fix: `slices.Clone` the middlewares before the maker closure captures them, with a test that reuses the
slice. Surfaced reviewing PR #26.
