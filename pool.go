package pool

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"math/rand"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/go-pkgz/pool/metrics"
)

// WorkerGroup represents a pool of workers processing items in parallel.
// Supports both direct item processing and batching modes.
type WorkerGroup[T any] struct {
	poolSize         int                 // number of workers (goroutines)
	workerChanSize   int                 // size of worker channels
	workerCompleteFn WorkerCompleteFn[T] // completion callback function, called by each worker on completion
	poolCompleteFn   GroupCompleteFn[T]  // pool-level completion callback, called once when all workers are done
	continueOnError  bool                // don't terminate on first error
	chunkFn          func(T) string      // worker selector function
	worker           Worker[T]           // worker function
	workerMaker      WorkerMaker[T]      // worker maker function

	metrics *metrics.Value // shared metrics

	workersCh     []chan T     // workers input channels
	sharedCh      chan T       // shared input channel for all workers
	activeWorkers atomic.Int32 // track number of active workers

	// batching support
	batchSize     int        // if > 0, accumulate items up to this size
	accumulators  [][]T      // per-worker accumulators for batching
	workerBatchCh []chan []T // per-worker batch channels
	sharedBatchCh chan []T   // shared batch channel

	eg        *errgroup.Group
	activated atomic.Bool
	ctx       context.Context // errgroup context, cancelled by a failing worker as well as by the caller
	callerCtx context.Context // context passed to Go, cancelled only by the caller

	// completeErr keeps the pool completion error because the errgroup retains only the first error.
	// written by the last worker to finish, read after eg.Wait
	completeErr error

	// errors of the workers if the pool continues on error. not returned to the errgroup, which would
	// cancel the other workers on the first one. read once eg.Wait has returned
	errsMu    sync.Mutex // guards flushErr too
	totalErrs int        // number of failed items
	lastErr   error      // error of the last failed item
	finishErr error      // errors of workerCompleteFn
	flushErr  error      // set if Close was interrupted and lost items of a running pool

	sendMu sync.Mutex
}

// Worker is the interface that wraps the Do method.
type Worker[T any] interface {
	Do(ctx context.Context, v T) error
}

// WorkerFunc is an adapter to allow the use of ordinary functions as Workers.
type WorkerFunc[T any] func(ctx context.Context, v T) error

// Do calls f(ctx, v).
func (f WorkerFunc[T]) Do(ctx context.Context, v T) error { return f(ctx, v) }

// WorkerMaker is a function that returns a new Worker
type WorkerMaker[T any] func() Worker[T]

// WorkerCompleteFn called on worker completion
type WorkerCompleteFn[T any] func(ctx context.Context, id int, worker Worker[T]) error

// GroupCompleteFn called once when all workers are done
type GroupCompleteFn[T any] func(ctx context.Context) error

// Send func called by worker code to publish results
type Send[T any] func(val T) error

// New creates a worker pool with a shared worker instance.
// All goroutines share the same worker, suitable for stateless processing.
func New[T any](size int, worker Worker[T]) *WorkerGroup[T] {
	p := newGroup[T](size)
	p.worker = worker
	return p
}

// NewStateful creates a worker pool where each goroutine gets its own worker instance.
// Suitable for operations requiring state (e.g., database connections).
func NewStateful[T any](size int, maker func() Worker[T]) *WorkerGroup[T] {
	p := newGroup[T](size)
	p.workerMaker = maker
	return p
}

func newGroup[T any](size int) *WorkerGroup[T] {
	size = max(size, 1)
	p := &WorkerGroup[T]{
		poolSize:       size,
		workerChanSize: 1,
		batchSize:      10,
		workersCh:      make([]chan T, size),
		workerBatchCh:  make([]chan []T, size),
		accumulators:   make([][]T, size),
	}
	p.initChannels(size)
	return p
}

// initChannels makes the shared channels with sharedSize and each worker's channels with workerChanSize,
// which has to be set before the call. the default sizes differ
func (p *WorkerGroup[T]) initChannels(sharedSize int) {
	p.sharedCh = make(chan T, sharedSize)
	p.sharedBatchCh = make(chan []T, sharedSize)
	for i := range p.poolSize {
		p.workersCh[i] = make(chan T, p.workerChanSize)
		p.workerBatchCh[i] = make(chan []T, p.workerChanSize)
	}
}

// WithWorkerChanSize sets channel buffer size: of each worker's channel with WithChunkFn,
// of the single channel shared by all workers without it.
// Larger sizes can help with bursty workloads but increase memory usage.
// Default: 1 for a worker's channel, pool size for the shared channel
func (p *WorkerGroup[T]) WithWorkerChanSize(size int) *WorkerGroup[T] {
	p.workerChanSize = max(size, 1)
	p.initChannels(p.workerChanSize)
	return p
}

// WithWorkerCompleteFn sets callback executed when a worker completes without an error.
// A worker stopped by an error or a canceled context doesn't get it, unless WithContinueOnError is set.
// Useful for finalization of worker resources.
// Default: none (disabled)
func (p *WorkerGroup[T]) WithWorkerCompleteFn(fn WorkerCompleteFn[T]) *WorkerGroup[T] {
	p.workerCompleteFn = fn
	return p
}

// WithPoolCompleteFn sets callback executed once when all workers are done.
// Skipped if the context passed to Go was canceled, but not if its deadline expired.
func (p *WorkerGroup[T]) WithPoolCompleteFn(fn GroupCompleteFn[T]) *WorkerGroup[T] {
	p.poolCompleteFn = fn
	return p
}

// WithChunkFn enables predictable item distribution.
// Items with the same key (returned by fn) are processed by the same worker.
// Useful for maintaining order within groups of related items.
// Default: none (random distribution)
func (p *WorkerGroup[T]) WithChunkFn(fn func(T) string) *WorkerGroup[T] {
	p.chunkFn = fn
	return p
}

// WithContinueOnError sets whether the pool should continue on error.
// Default: false
func (p *WorkerGroup[T]) WithContinueOnError() *WorkerGroup[T] {
	p.continueOnError = true
	return p
}

// WithBatchSize enables item batching with specified size.
// Items are accumulated until batch is full before processing.
// Set to 0 to disable batching. Negative values are treated as 0.
// Default: 10
func (p *WorkerGroup[T]) WithBatchSize(size int) *WorkerGroup[T] {
	if size < 0 {
		size = 0
	}
	p.batchSize = size
	if size > 0 {
		// initialize accumulators with capacity
		for i := range p.poolSize {
			p.accumulators[i] = make([]T, 0, size)
		}
	}
	return p
}

// Submit adds an item to the pool for processing. May block if worker channels are full,
// until there is room or the pool is stopped by an error or a canceled context. The item may be lost then.
// Not thread-safe, intended for use by the main thread ot a single producer's thread.
func (p *WorkerGroup[T]) Submit(v T) {
	// check context early
	select {
	case <-p.ctx.Done():
		return // don't submit if context is cancelled
	default:
	}

	var id int
	if p.chunkFn != nil {
		id = p.chunkID(v)
	} else if p.batchSize > 0 {
		id = rand.Intn(p.poolSize) //nolint:gosec // no need for secure random here
	}
	itemCh, batchCh := p.channels(id)
	if p.batchSize == 0 {
		select {
		case itemCh <- v:
		case <-p.ctx.Done():
		}
		return
	}

	p.accumulators[id] = append(p.accumulators[id], v)
	batch := p.accumulators[id]
	if len(batch) < p.batchSize {
		return
	}

	select {
	case batchCh <- batch:
		p.accumulators[id] = make([]T, 0, p.batchSize)
	case <-p.ctx.Done():
	}
}

// channels returns the pair shared by all workers, or the worker's own pair with WithChunkFn
func (p *WorkerGroup[T]) channels(id int) (itemCh chan T, batchCh chan []T) {
	if p.chunkFn == nil {
		return p.sharedCh, p.sharedBatchCh
	}
	return p.workersCh[id], p.workerBatchCh[id]
}

// chunkID returns ID of the worker for the item's key
func (p *WorkerGroup[T]) chunkID(v T) int {
	h := fnv.New32a()
	_, _ = h.Write([]byte(p.chunkFn(v)))
	return int(h.Sum32() % uint32(p.poolSize)) //nolint:gosec // no risk of overflow
}

// Send adds an item to the pool for processing.
// Safe for concurrent use, intended for worker-to-pool submissions or for use by multiple concurrent producers.
func (p *WorkerGroup[T]) Send(v T) {
	p.sendMu.Lock()
	defer p.sendMu.Unlock()
	p.Submit(v)
}

// Go activates the pool and starts worker goroutines.
// Must be called before submitting items.
func (p *WorkerGroup[T]) Go(ctx context.Context) error {
	if !p.activated.CompareAndSwap(false, true) {
		return fmt.Errorf("workers pool already activated")
	}

	var egCtx context.Context
	p.eg, egCtx = errgroup.WithContext(ctx)
	p.ctx = egCtx
	p.callerCtx = ctx

	// create metrics context for all workers
	metricsCtx := metrics.Make(egCtx, p.poolSize)
	p.metrics = metrics.Get(metricsCtx)

	// set initial count
	p.activeWorkers.Store(int32(p.poolSize)) //nolint:gosec // no risk of overflow

	// start all goroutines (workers)
	for i := range p.poolSize {
		withWorkerIDctx := metrics.WithWorkerID(metricsCtx, i)
		workerCh, batchCh := p.channels(i)
		r := workerRequest[T]{inCh: workerCh, batchCh: batchCh, m: p.metrics, id: i}
		p.eg.Go(p.workerProc(withWorkerIDctx, r))
	}

	return nil
}

// workerRequest is a request to worker goroutine containing all necessary data
type workerRequest[T any] struct {
	inCh    <-chan T
	batchCh <-chan []T
	m       *metrics.Value
	id      int
}

// workerProc is a worker goroutine function, reads from the input channel and processes records
func (p *WorkerGroup[T]) workerProc(wCtx context.Context, r workerRequest[T]) func() error {
	return func() error {
		var totalErrs int

		initEndTmr := r.m.StartTimer(r.id, metrics.TimerInit)
		worker := p.worker
		if p.workerMaker != nil {
			worker = p.workerMaker()
		}
		initEndTmr()

		lastActivity := time.Now()

		recordResult := func(err error) error {
			if err == nil {
				r.m.IncProcessed(r.id)
				return nil
			}
			r.m.IncErrors(r.id)
			totalErrs++
			err = fmt.Errorf("worker %d failed: %w", r.id, err)
			if !p.continueOnError {
				return err
			}
			p.addItemError(err)
			return nil
		}

		processItem := func(v T) error {
			r.m.AddWaitTime(r.id, time.Since(lastActivity))
			if err := wCtx.Err(); err != nil {
				return err // an item can win the select over cancellation
			}
			end := r.m.StartTimer(r.id, metrics.TimerProc)
			err := worker.Do(wCtx, v)
			end()
			lastActivity = time.Now()
			return recordResult(err)
		}

		processBatch := func(items []T) error {
			r.m.AddWaitTime(r.id, time.Since(lastActivity))
			end := r.m.StartTimer(r.id, metrics.TimerProc)
			var err error
			for _, v := range items {
				if err = wCtx.Err(); err != nil {
					break
				}
				if err = recordResult(worker.Do(wCtx, v)); err != nil {
					break
				}
			}
			end()
			lastActivity = time.Now()
			return err
		}

		for r.inCh != nil || r.batchCh != nil {
			select {
			case <-wCtx.Done():
				r.m.AddWaitTime(r.id, time.Since(lastActivity))
				return p.finishWorker(wCtx, r.id, worker, wCtx.Err(), totalErrs)

			case v, ok := <-r.inCh:
				if !ok {
					r.inCh = nil
					continue
				}
				if err := processItem(v); err != nil {
					return p.finishWorker(wCtx, r.id, worker, err, totalErrs)
				}

			case batch, ok := <-r.batchCh:
				if !ok {
					r.batchCh = nil
					continue
				}
				if err := processBatch(batch); err != nil {
					return p.finishWorker(wCtx, r.id, worker, err, totalErrs)
				}
			}
		}

		// closed channels can win the select over cancellation. only the caller's context
		// distinguishes a canceled run from a worker failure.
		r.m.AddWaitTime(r.id, time.Since(lastActivity))
		return p.finishWorker(wCtx, r.id, worker, p.callerCtx.Err(), totalErrs)
	}
}

// finishWorker handles worker completion logic
func (p *WorkerGroup[T]) finishWorker(ctx context.Context, id int, worker Worker[T], lastErr error, totalErrs int) error {
	// worker completion should be called only if we are continuing on error or no error
	complete := p.workerCompleteFn != nil && (lastErr == nil || p.continueOnError)
	if complete && !p.continueOnError && ctx.Err() != nil {
		// closed channels can win the select over cancellation. a failed worker returns its own error, but a
		// callback skipped after the caller canceled has to be reported
		complete, lastErr = false, p.callerCtx.Err()
	}
	if complete {
		wrapFinTmr := p.metrics.StartTimer(id, metrics.TimerWrap)
		if e := p.workerCompleteFn(ctx, id, worker); e != nil {
			e = fmt.Errorf("complete worker func for %d failed: %w", id, e)
			if p.continueOnError {
				p.addFinishError(e)
			} else {
				lastErr = e
			}
		}
		wrapFinTmr()
	}

	activeWorkers := p.activeWorkers.Add(-1)

	// pool completion should be called when this is the last worker regardless of error state,
	// except when the caller cancelled. checked on callerCtx rather than on lastErr, which also
	// carries the errgroup's cancellation after a peer worker failed
	ctxErr := p.callerCtx.Err()
	if lastErr == nil && activeWorkers == 0 && p.poolCompleteFn != nil && errors.Is(ctxErr, context.Canceled) {
		lastErr = ctxErr // cancelled while workerCompleteFn was running, the skipped completion has to be reported
	}
	if activeWorkers == 0 && p.poolCompleteFn != nil && !errors.Is(ctxErr, context.Canceled) {
		cctx := completionCtx{Context: p.callerCtx, values: context.WithoutCancel(ctx)}
		//nolint:contextcheck // callerCtx is deliberate, it is the only context the caller alone controls
		if e := p.poolCompleteFn(cctx); e != nil {
			p.completeErr = fmt.Errorf("complete pool func for %d failed: %w", id, e)
		}
	}

	if lastErr == nil || p.continueOnError {
		return lastErr // of a pool that continues on error, it is the caller's cancellation only
	}
	return fmt.Errorf("total errors: %d, last error: %w", totalErrs, lastErr)
}

// addItemError records the error of a failed item for waitWorkers
func (p *WorkerGroup[T]) addItemError(err error) {
	p.errsMu.Lock()
	defer p.errsMu.Unlock()
	p.totalErrs++
	p.lastErr = err
}

// addFinishError records the error of workerCompleteFn for waitWorkers
func (p *WorkerGroup[T]) addFinishError(err error) {
	p.errsMu.Lock()
	defer p.errsMu.Unlock()
	p.finishErr = joinErrors(p.finishErr, err)
}

// completionCtx takes cancellation, deadline and cause from the caller and values from the worker.
type completionCtx struct {
	context.Context // caller's context: Deadline, Done, Err
	values          context.Context
}

// Value returns the worker context's value for key, falling back to the caller's context. the
// worker context is derived from the caller's, so the fallback only finds what WithoutCancel hides,
// the caller's cancellation, which context.Cause and derived contexts look up through Value
func (c completionCtx) Value(key any) any {
	if v := c.values.Value(key); v != nil {
		return v
	}
	return c.Context.Value(key)
}

// waitWorkers waits for all workers and combines worker, completion and flush errors.
func (p *WorkerGroup[T]) waitWorkers() error {
	err := p.eg.Wait()
	p.errsMu.Lock() // workers of a stopped pool don't wait for Close
	flushErr := p.flushErr
	p.errsMu.Unlock()
	if p.continueOnError {
		if err = joinErrors(p.lastErr, p.finishErr, err); err != nil {
			err = fmt.Errorf("total errors: %d, last error: %w", p.totalErrs, err)
		}
	}
	return joinErrors(err, p.completeErr, flushErr)
}

// joinErrors joins errors like errors.Join, but returns a lone error as is, a join of one would
// hide it from errors.Unwrap
func joinErrors(errs ...error) error {
	errs = slices.DeleteFunc(errs, func(err error) bool { return err == nil })
	if len(errs) == 1 {
		return errs[0]
	}
	return errors.Join(errs...)
}

// Close pool. Has to be called by producer as the indication of "all records submitted".
// The call is blocking till all processing completed by workers or context is cancelled.
// After this call pool can't be reused. Returns an error if any happened during the run.
// Note: Close always closes channels to ensure workers can exit, even if context times out.
// Workers must respect either the context or channel closure to exit cleanly.
func (p *WorkerGroup[T]) Close(ctx context.Context) error {
	ctxErr := p.flushAccumulators(ctx)
	lost := ctxErr != nil && slices.ContainsFunc(p.accumulators, func(items []T) bool { return len(items) > 0 })
	running := p.activeWorkers.Load() > 0 && p.callerCtx.Err() == nil && p.ctx.Err() == nil
	if lost && running { // a stopped pool returns its own error from Wait
		p.errsMu.Lock()
		p.flushErr = fmt.Errorf("failed to flush remaining items: %w", ctxErr)
		p.errsMu.Unlock()
	}

	// always close channels to allow workers to exit
	close(p.sharedCh)
	close(p.sharedBatchCh)
	for i := range p.poolSize {
		close(p.workersCh[i])
		close(p.workerBatchCh[i])
	}

	// if context timed out during flush, return that error
	if ctxErr != nil {
		return ctxErr
	}

	return p.waitWithContext(ctx)
}

func (p *WorkerGroup[T]) waitWithContext(ctx context.Context) error {
	done := make(chan error, 1)
	go func() {
		done <- p.waitWorkers()
	}()

	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// flushAccumulators flushes remaining batch items. Returns context error if flush was interrupted.
func (p *WorkerGroup[T]) flushAccumulators(ctx context.Context) error {
	// if context already canceled, skip flush
	if ctx.Err() != nil {
		return ctx.Err()
	}

	if p.batchSize == 0 {
		return nil
	}

	for i, acc := range p.accumulators {
		if len(acc) == 0 {
			continue
		}

		_, ch := p.channels(i)
		select {
		case ch <- acc:
		case <-ctx.Done():
			return ctx.Err()
		case <-p.ctx.Done():
			// pool context cancelled, workers exiting
		}
		p.accumulators[i] = nil // help GC
	}
	return nil
}

// Wait till all workers completed. Returns the errors of workers and completion callbacks, and an error
// if Close was interrupted before it could queue all remaining batches.
// Respects context cancellation and timeouts.
func (p *WorkerGroup[T]) Wait(ctx context.Context) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return p.waitWithContext(ctx)
}

// Metrics returns combined metrics from all workers
func (p *WorkerGroup[T]) Metrics() *metrics.Value {
	return p.metrics
}

// Middleware wraps worker and adds functionality
type Middleware[T any] func(Worker[T]) Worker[T]

// Use applies middlewares to the worker group's worker. Middlewares are applied
// in the same order as they are provided, matching the HTTP middleware pattern in Go.
// The first middleware is the outermost wrapper, and the last middleware is the
// innermost wrapper closest to the original worker.
// Each call to Use wraps the result of the previous calls, so middlewares added by a later call run first.
func (p *WorkerGroup[T]) Use(middlewares ...Middleware[T]) *WorkerGroup[T] {
	if len(middlewares) == 0 {
		return p
	}
	middlewares = slices.Clone(middlewares) // the caller can change the slice before a stateful pool makes its workers

	wrap := func(w Worker[T]) Worker[T] {
		for _, mw := range slices.Backward(middlewares) {
			w = mw(w)
		}
		return w
	}
	if p.workerMaker != nil {
		maker := p.workerMaker
		p.workerMaker = func() Worker[T] { return wrap(maker()) }
	} else {
		p.worker = wrap(p.worker)
	}
	return p
}
