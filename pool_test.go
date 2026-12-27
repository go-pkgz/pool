package pool

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-pkgz/pool/metrics"
)

func TestPool_Basic(t *testing.T) {
	var processed []string
	var mu sync.Mutex

	worker := WorkerFunc[string](func(_ context.Context, v string) error {
		mu.Lock()
		processed = append(processed, v)
		mu.Unlock()
		return nil
	})

	p := New[string](2, worker)
	require.NoError(t, p.Go(context.Background()))

	inputs := []string{"1", "2", "3", "4", "5"}
	for _, v := range inputs {
		p.Submit(v)
	}

	require.NoError(t, p.Close(context.Background()))

	sort.Strings(processed)
	assert.Equal(t, inputs, processed)
}

func TestPool_ChunkDistribution(t *testing.T) {
	var workerCounts [2]int32

	worker := WorkerFunc[string](func(ctx context.Context, _ string) error {
		id := metrics.WorkerID(ctx)
		atomic.AddInt32(&workerCounts[id], 1)
		return nil
	})

	p := New[string](2, worker).WithChunkFn(func(v string) string { return v })
	require.NoError(t, p.Go(context.Background()))

	// submit same value multiple times, should always go to same worker
	for range 10 {
		p.Submit("test1")
	}
	require.NoError(t, p.Close(context.Background()))

	// verify all items went to the same worker
	assert.True(t, workerCounts[0] == 0 || workerCounts[1] == 0)
	assert.Equal(t, int32(10), workerCounts[0]+workerCounts[1])
}

func TestPool_ErrorHandling_StopOnError(t *testing.T) {
	errTest := errors.New("test error")
	var processedCount atomic.Int32

	worker := WorkerFunc[string](func(_ context.Context, v string) error {
		if v == "error" {
			return errTest
		}
		processedCount.Add(1)
		return nil
	})

	p := New[string](1, worker)
	require.NoError(t, p.Go(context.Background()))

	p.Submit("ok1")
	p.Submit("error")
	p.Submit("ok2") // should not be processed

	err := p.Close(context.Background())
	require.ErrorIs(t, err, errTest)
	assert.Equal(t, int32(1), processedCount.Load())
}

func TestPool_ErrorHandling_ContinueOnError(t *testing.T) {
	errTest := errors.New("test error")
	var processedCount atomic.Int32

	worker := WorkerFunc[string](func(_ context.Context, v string) error {
		if v == "error" {
			return errTest
		}
		processedCount.Add(1)
		return nil
	})

	p := New[string](1, worker).WithContinueOnError()
	require.NoError(t, p.Go(context.Background()))

	p.Submit("ok1")
	p.Submit("error")
	p.Submit("ok2")

	err := p.Close(context.Background())
	require.ErrorIs(t, err, errTest)
	assert.Equal(t, int32(2), processedCount.Load())
}

func TestPool_ContextCancellation(t *testing.T) {
	worker := WorkerFunc[string](func(ctx context.Context, _ string) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
			return nil
		}
	})

	p := New[string](1, worker)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	require.NoError(t, p.Go(ctx))
	p.Submit("test")

	err := p.Close(context.Background())
	assert.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestPool_NoMoreItemsAfterCancellation(t *testing.T) {
	tbl := []struct {
		name             string
		batchSize, items int
		continueOnError  bool
	}{
		{name: "rest of a batch", batchSize: 10, items: 10},
		{name: "rest of a batch, continue on error", batchSize: 10, items: 10, continueOnError: true},
		{name: "queued batches", batchSize: 1, items: 20},
		{name: "queued items", batchSize: 0, items: 20},
		{name: "queued items, continue on error", batchSize: 0, items: 20, continueOnError: true},
	}
	for _, tt := range tbl {
		t.Run(tt.name, func(t *testing.T) {
			for range 20 { // a worker picks at random between the cancellation and an item that is ready
				ctx, cancel := context.WithCancel(context.Background())
				submitted := make(chan struct{})
				var processed atomic.Int32
				p := New[int](1, WorkerFunc[int](func(context.Context, int) error {
					<-submitted
					processed.Add(1)
					cancel()
					return nil
				})).WithBatchSize(tt.batchSize).WithWorkerChanSize(tt.items)
				if tt.continueOnError {
					p.WithContinueOnError()
				}
				require.NoError(t, p.Go(ctx))
				for i := range tt.items {
					p.Submit(i)
				}
				close(submitted)
				require.EqualError(t, p.Close(context.Background()), "total errors: 0, last error: context canceled")
				require.Equal(t, int32(1), processed.Load(), "items processed")
				assert.Equal(t, 1, p.Metrics().GetStats().Processed)
			}
		})
	}
}

func TestPool_NoMoreItemsAfterPeerFailure(t *testing.T) {
	var processed atomic.Int32
	started := make(chan struct{})
	p := New[string](2, WorkerFunc[string](func(ctx context.Context, v string) error {
		if v == "b" {
			<-started
			return errors.New("failed")
		}
		if processed.Add(1) == 1 {
			close(started)
		}
		<-ctx.Done() // canceled by the failure of the other worker
		return nil
	})).WithBatchSize(5).WithChunkFn(func(v string) string { return v }) // "a" and "b" go to different workers
	require.NoError(t, p.Go(context.Background()))
	for range 5 {
		p.Submit("a")
	}
	p.Submit("b")
	require.EqualError(t, p.Close(context.Background()), "total errors: 1, last error: worker 1 failed: failed")
	assert.Equal(t, int32(1), processed.Load(), "items processed by the worker that didn't fail")
}

func TestPool_StatefulWorker(t *testing.T) {
	type statefulWorker struct {
		count int
	}

	var totalProcessed atomic.Int32

	workerMaker := func() Worker[string] {
		w := &statefulWorker{}
		return WorkerFunc[string](func(_ context.Context, _ string) error {
			w.count++
			totalProcessed.Add(1)
			time.Sleep(time.Millisecond) // even with sleep it's safe
			return nil
		})
	}

	p := NewStateful[string](2, workerMaker).WithWorkerChanSize(5)
	require.NoError(t, p.Go(context.Background()))

	// submit more items to increase chance of concurrent processing
	for range 100 {
		p.Submit("test")
	}
	assert.NoError(t, p.Close(context.Background()))
	assert.Equal(t, int32(100), totalProcessed.Load(), "all items should be processed by stateful workers")
}

func TestPool_WithWorkerChanSize(t *testing.T) {
	worker := WorkerFunc[int](func(_ context.Context, v int) error {
		return nil
	})

	t.Run("New with custom channel size", func(t *testing.T) {
		p := New[int](2, worker).WithWorkerChanSize(10)

		// channels should have the configured size
		for i, ch := range p.workersCh {
			assert.Equal(t, 10, cap(ch), "worker channel %d should have capacity 10", i)
		}
		for i, ch := range p.workerBatchCh {
			assert.Equal(t, 10, cap(ch), "batch channel %d should have capacity 10", i)
		}
	})

	t.Run("NewStateful with custom channel size", func(t *testing.T) {
		p := NewStateful[int](2, func() Worker[int] { return worker }).WithWorkerChanSize(15)

		// channels should have the configured size
		for i, ch := range p.workersCh {
			assert.Equal(t, 15, cap(ch), "worker channel %d should have capacity 15", i)
		}
		for i, ch := range p.workerBatchCh {
			assert.Equal(t, 15, cap(ch), "batch channel %d should have capacity 15", i)
		}
	})

	t.Run("default channel size", func(t *testing.T) {
		p := New[int](2, worker)
		// without WithWorkerChanSize, should use default size of 1
		for i, ch := range p.workersCh {
			assert.Equal(t, 1, cap(ch), "worker channel %d should have default capacity 1", i)
		}
	})

	t.Run("shared channels with custom size", func(t *testing.T) {
		// when WithChunkFn is not used, workers use shared channels
		p := New[int](2, worker).WithWorkerChanSize(20)

		assert.Equal(t, 20, cap(p.sharedCh), "shared channel should have capacity 20")
		assert.Equal(t, 20, cap(p.sharedBatchCh), "shared batch channel should have capacity 20")
	})

	t.Run("shared channels default size", func(t *testing.T) {
		// shared channels default to poolSize for better throughput with multiple consumers
		p := New[int](2, worker)

		assert.Equal(t, 2, cap(p.sharedCh), "shared channel should have default capacity equal to poolSize")
		assert.Equal(t, 2, cap(p.sharedBatchCh), "shared batch channel should have default capacity equal to poolSize")
	})
}

func TestPool_Wait(t *testing.T) {
	processed := make(map[string]bool)
	var mu sync.Mutex

	worker := WorkerFunc[string](func(_ context.Context, v string) error {
		time.Sleep(10 * time.Millisecond) // simulate work
		mu.Lock()
		processed[v] = true
		mu.Unlock()
		return nil
	})

	p := New[string](2, worker)
	require.NoError(t, p.Go(context.Background()))

	// submit in a separate goroutine since we'll use Wait
	go func() {
		inputs := []string{"1", "2", "3"}
		for _, v := range inputs {
			p.Submit(v)
		}
		err := p.Close(context.Background())
		assert.NoError(t, err)
	}()

	// wait for completion
	require.NoError(t, p.Wait(context.Background()))

	// verify all items were processed
	mu.Lock()
	require.Len(t, processed, 3)
	for _, v := range []string{"1", "2", "3"} {
		require.True(t, processed[v], "item %s was not processed", v)
	}
	mu.Unlock()
}

func TestPool_Wait_WithError(t *testing.T) {
	errTest := errors.New("test error")
	worker := WorkerFunc[string](func(_ context.Context, v string) error {
		if v == "error" {
			return errTest
		}
		return nil
	})

	p := New[string](1, worker)
	require.NoError(t, p.Go(context.Background()))

	go func() {
		p.Submit("ok")
		p.Submit("error")
		err := p.Close(context.Background())
		assert.Error(t, err)
	}()

	err := p.Wait(context.Background())
	require.Error(t, err)
	require.ErrorIs(t, err, errTest)
}

func TestPool_Distribution(t *testing.T) {
	t.Run("shared channel distribution", func(t *testing.T) {
		const n = 10000
		var counts [2]int32
		var processed [n]int32
		var started atomic.Int32
		bothStarted := make(chan struct{})
		worker := WorkerFunc[int](func(ctx context.Context, v int) error {
			atomic.AddInt32(&processed[v], 1)
			if atomic.AddInt32(&counts[metrics.WorkerID(ctx)], 1) > 1 {
				return nil
			}
			// the scheduler decides who gets the next item, so the first one holds its worker until the other has one too
			if started.Add(1) == 2 {
				close(bothStarted)
			}
			select {
			case <-bothStarted:
				return nil
			case <-time.After(10 * time.Second):
				return errors.New("the other worker got no items")
			}
		})

		p := New[int](2, worker)
		require.NoError(t, p.Go(context.Background()))
		for i := range n {
			p.Submit(i)
		}
		require.NoError(t, p.Close(context.Background()))

		for i := range processed {
			require.Equal(t, int32(1), processed[i], "item %d", i)
		}
		t.Logf("workers distribution: %v", counts)
	})

	t.Run("chunked distribution", func(t *testing.T) {
		var counts [2]int32
		worker := WorkerFunc[int](func(ctx context.Context, _ int) error {
			atomic.AddInt32(&counts[metrics.WorkerID(ctx)], 1)
			return nil
		})

		p := New[int](2, worker).WithChunkFn(func(v int) string {
			return fmt.Sprintf("key-%d", v%10) // 10 different keys
		})
		require.NoError(t, p.Go(context.Background()))

		const n = 10000
		for i := range n {
			p.Submit(i)
		}
		require.NoError(t, p.Close(context.Background()))

		// chunked distribution should still be roughly equal
		diff := math.Abs(float64(counts[0]-counts[1])) / float64(n)
		require.Less(t, diff, 0.1, "chunked distribution difference %v should be less than 10%%", diff)
		t.Logf("workers distribution: %v, difference: %.2f%%", counts, diff*100)
	})
}

func TestPool_Metrics(t *testing.T) {
	t.Run("basic metrics", func(t *testing.T) {
		var processed atomic.Int32
		worker := WorkerFunc[int](func(ctx context.Context, _ int) error {
			time.Sleep(time.Millisecond) // simulate work
			processed.Add(1)
			return nil
		})

		p := New[int](2, worker)
		require.NoError(t, p.Go(context.Background()))

		for i := range 10 {
			p.Submit(i)
		}
		require.NoError(t, p.Close(context.Background()))

		stats := p.Metrics().GetStats()
		assert.Equal(t, int(processed.Load()), stats.Processed)
		assert.Equal(t, 0, stats.Errors)
		assert.Equal(t, 0, stats.Dropped)
		assert.Greater(t, stats.ProcessingTime, time.Duration(0))
	})

	t.Run("metrics with errors", func(t *testing.T) {
		var errs, processed int32
		worker := WorkerFunc[int](func(ctx context.Context, v int) error {
			if v%2 == 0 {
				atomic.AddInt32(&errs, 1)
				return errors.New("even number")
			}
			atomic.AddInt32(&processed, 1)
			return nil
		})

		p := New[int](2, worker).WithContinueOnError()
		require.NoError(t, p.Go(context.Background()))

		for i := range 10 {
			p.Submit(i)
		}
		require.Error(t, p.Close(context.Background()))

		stats := p.Metrics().GetStats()
		assert.Equal(t, int(atomic.LoadInt32(&processed)), stats.Processed)
		assert.Equal(t, int(atomic.LoadInt32(&errs)), stats.Errors)
		assert.Equal(t, 0, stats.Dropped)
	})

	t.Run("metrics timing", func(t *testing.T) {
		processed := make(chan struct{}, 2)
		worker := WorkerFunc[int](func(_ context.Context, _ int) error {
			// signal when processing starts
			start := time.Now()
			time.Sleep(10 * time.Millisecond)
			processed <- struct{}{}
			t.Logf("processed item in %v", time.Since(start))
			return nil
		})

		p := New[int](2, worker).WithBatchSize(0) // disable batching
		require.NoError(t, p.Go(context.Background()))

		p.Submit(1)
		p.Submit(2)

		// wait for both items to be processed
		for range 2 {
			select {
			case <-processed:
			case <-time.After(time.Second):
				t.Fatal("timeout waiting for processing")
			}
		}

		require.NoError(t, p.Close(context.Background()))

		stats := p.Metrics().GetStats()
		assert.Equal(t, 2, stats.Processed)

		// verify timing is reasonable but don't be too strict
		assert.Greater(t, stats.ProcessingTime, time.Millisecond,
			"processing time should be measurable")
		assert.Greater(t, stats.TotalTime, time.Millisecond,
			"total time should be measurable")
		assert.Less(t, stats.ProcessingTime, time.Second,
			"processing time should be reasonable")
	})

	t.Run("per worker stats", func(t *testing.T) {
		var processed, errs int32
		worker := WorkerFunc[int](func(ctx context.Context, v int) error {
			time.Sleep(time.Millisecond)
			if v%2 == 0 {
				atomic.AddInt32(&errs, 1)
				return errors.New("even error")
			}
			atomic.AddInt32(&processed, 1)
			return nil
		})

		p := New[int](2, worker).WithContinueOnError()
		require.NoError(t, p.Go(context.Background()))

		// submit enough items to ensure both workers get some
		n := 100
		for i := range n {
			p.Submit(i)
		}
		require.Error(t, p.Close(context.Background()))

		stats := p.Metrics().GetStats()
		assert.Equal(t, int(atomic.LoadInt32(&processed)), stats.Processed)
		assert.Equal(t, int(atomic.LoadInt32(&errs)), stats.Errors)
		assert.Greater(t, stats.ProcessingTime, 40*time.Millisecond,
			"processing time should be significant with 100 tasks")
		assert.Less(t, stats.ProcessingTime, time.Second,
			"processing time should be reasonable")
	})
}

func TestPool_ContinueOnErrorOtherWorkers(t *testing.T) {
	// item "a" goes to worker 0 and fails, items "b" go to worker 1
	errFailed := errors.New("failed")
	newPool := func(do func(ctx context.Context) error) *WorkerGroup[string] {
		return New[string](2, WorkerFunc[string](func(ctx context.Context, v string) error {
			if v == "a" {
				return errFailed
			}
			return do(ctx)
		})).WithChunkFn(func(v string) string { return v }).WithBatchSize(1).WithWorkerChanSize(10).WithContinueOnError()
	}
	const items = 10
	var processed atomic.Int32
	process := func(ctx context.Context) error {
		time.Sleep(time.Millisecond)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		processed.Add(1)
		return nil
	}

	t.Run("process all items after a failed one", func(t *testing.T) {
		processed.Store(0)
		p := newPool(process)
		require.NoError(t, p.Go(context.Background()))
		p.Submit("a")
		for range items {
			p.Submit("b")
		}
		require.EqualError(t, p.Close(context.Background()), "total errors: 1, last error: worker 0 failed: failed")
		assert.Equal(t, int32(items), processed.Load())
	})

	t.Run("process all items after a failed completion", func(t *testing.T) {
		processed.Store(0)
		p := newPool(process).WithWorkerCompleteFn(func(_ context.Context, id int, _ Worker[string]) error {
			if id == 0 {
				return errFailed
			}
			return nil
		})
		require.NoError(t, p.Go(context.Background()))
		for range items {
			p.Submit("b")
		}
		err := p.Close(context.Background())
		require.EqualError(t, err, "total errors: 0, last error: complete worker func for 0 failed: failed")
		assert.Equal(t, int32(items), processed.Load())
	})

	t.Run("the error of a completion stays with the one of an item", func(t *testing.T) {
		completed := make(chan struct{})
		errItem := errors.New("item failed")
		p := newPool(func(context.Context) error {
			<-completed
			return errItem
		}).WithWorkerCompleteFn(func(_ context.Context, id int, _ Worker[string]) error {
			if id == 0 {
				defer close(completed)
				return errFailed
			}
			return nil
		})
		require.NoError(t, p.Go(context.Background()))
		p.Submit("b")
		require.EqualError(t, p.Close(context.Background()),
			"total errors: 1, last error: worker 1 failed: item failed\ncomplete worker func for 0 failed: failed")
	})

	t.Run("the last failed item is reported, not the last worker", func(t *testing.T) {
		processing := make(chan struct{})
		var p *WorkerGroup[string]
		p = New[string](2, WorkerFunc[string](func(_ context.Context, v string) error {
			switch v {
			case "a": // worker 0, fails first and is done last
				return errFailed
			case "c": // worker 0
				close(processing)
				assert.Eventually(t, func() bool { return p.activeWorkers.Load() == 1 }, 5*time.Second, time.Millisecond)
				return nil
			default: // worker 1
				<-processing
				return errors.New("failed last")
			}
		})).WithChunkFn(func(v string) string {
			return map[string]string{"a": "a", "b": "b", "c": "a"}[v]
		}).WithBatchSize(1).WithWorkerChanSize(10).WithContinueOnError()
		require.NoError(t, p.Go(context.Background()))
		p.Submit("a")
		p.Submit("c")
		p.Submit("b")
		require.EqualError(t, p.Close(context.Background()), "total errors: 2, last error: worker 1 failed: failed last")
	})

	t.Run("errors of all workers are counted", func(t *testing.T) {
		p := newPool(func(context.Context) error { return errFailed })
		require.NoError(t, p.Go(context.Background()))
		for range items {
			p.Submit("a")
			p.Submit("b")
		}
		err := p.Close(context.Background())
		require.ErrorIs(t, err, errFailed)
		assert.Contains(t, err.Error(), "total errors: 20, last error: worker ")
		assert.NotContains(t, err.Error(), "\n", "only the last error")
	})

	t.Run("cancellation and failed item are both reported", func(t *testing.T) {
		for _, first := range []int{0, 1} { // the worker that is done first
			ctx, cancel := context.WithCancel(context.Background())
			done := []chan struct{}{make(chan struct{}), make(chan struct{})}
			var cancelOnce sync.Once
			p := newPool(func(ctx context.Context) error {
				<-ctx.Done()
				return nil
			}).WithWorkerCompleteFn(func(_ context.Context, id int, _ Worker[string]) error {
				if id == 0 {
					cancelOnce.Do(cancel) // worker 0 has seen no cancellation, worker 1 gets it
				}
				if id != first {
					<-done[first]
				}
				close(done[id])
				return nil
			})
			require.NoError(t, p.Go(ctx))
			p.Submit("a")
			p.Submit("b")
			err := p.Close(context.Background())
			require.EqualError(t, err, "total errors: 1, last error: worker 0 failed: failed\ncontext canceled")
			require.ErrorIs(t, err, errFailed)
			require.ErrorIs(t, err, context.Canceled)
		}
	})

	t.Run("cancellation is reported once", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		p := New[string](5, WorkerFunc[string](func(context.Context, string) error { return nil })).WithContinueOnError()
		require.NoError(t, p.Go(ctx))
		cancel()
		require.EqualError(t, p.Close(context.Background()), "total errors: 0, last error: context canceled")
	})
}

func TestPool_MetricsString(t *testing.T) {
	worker := WorkerFunc[int](func(_ context.Context, _ int) error {
		time.Sleep(time.Millisecond)
		return nil
	})

	p := New[int](2, worker)
	require.NoError(t, p.Go(context.Background()))

	p.Submit(1)
	p.Submit(2)
	require.NoError(t, p.Close(context.Background()))

	// check stats string format
	stats := p.Metrics().GetStats()
	str := stats.String()
	assert.Contains(t, str, "processed:2")
	assert.Contains(t, str, "proc:")
	assert.Contains(t, str, "total:")

	// check user metrics string format
	p.Metrics().Add("custom", 5)
	str = p.Metrics().String()
	assert.Contains(t, str, "custom:5")
}

func TestPool_WorkerCompletion(t *testing.T) {
	t.Run("batch processing with errors", func(t *testing.T) {
		var processed []string
		var mu sync.Mutex
		worker := WorkerFunc[string](func(_ context.Context, v string) error {
			if v == "error" {
				return fmt.Errorf("test error")
			}
			mu.Lock()
			processed = append(processed, v)
			mu.Unlock()
			return nil
		})

		p := New[string](1, worker)
		require.NoError(t, p.Go(context.Background()))

		// submit items including error
		p.Submit("ok1")
		p.Submit("error")
		p.Submit("ok2")

		// should process until error
		err := p.Close(context.Background())
		require.Error(t, err)
		require.Contains(t, err.Error(), "test error")
		assert.Equal(t, []string{"ok1"}, processed)
	})

	t.Run("batch processing continues on error", func(t *testing.T) {
		var processed []string
		var mu sync.Mutex
		worker := WorkerFunc[string](func(_ context.Context, v string) error {
			if v == "error" {
				return fmt.Errorf("test error")
			}
			mu.Lock()
			processed = append(processed, v)
			mu.Unlock()
			return nil
		})

		p := New[string](1, worker).WithContinueOnError()
		require.NoError(t, p.Go(context.Background()))

		// submit items including error
		p.Submit("ok1")
		p.Submit("error")
		p.Submit("ok2")

		// should process all items despite error
		err := p.Close(context.Background())
		require.Error(t, err)
		assert.Equal(t, []string{"ok1", "ok2"}, processed)
	})

	t.Run("workerCompleteFn error", func(t *testing.T) {
		worker := WorkerFunc[string](func(_ context.Context, v string) error {
			return nil
		})

		completeFnError := fmt.Errorf("complete error")
		p := New[string](1, worker).WithWorkerCompleteFn(func(context.Context, int, Worker[string]) error {
			return completeFnError
		})
		require.NoError(t, p.Go(context.Background()))

		p.Submit("task")
		err := p.Close(context.Background())
		require.Error(t, err)
		require.ErrorIs(t, err, completeFnError)
	})

	t.Run("batch error prevents workerCompleteFn", func(t *testing.T) {
		var completeFnCalled bool
		worker := WorkerFunc[string](func(_ context.Context, v string) error {
			return fmt.Errorf("batch error")
		})

		p := New[string](1, worker).WithWorkerCompleteFn(func(context.Context, int, Worker[string]) error {
			completeFnCalled = true
			return nil
		})
		require.NoError(t, p.Go(context.Background()))

		p.Submit("task")
		err := p.Close(context.Background())
		require.Error(t, err)
		require.Contains(t, err.Error(), "batch error")
		assert.False(t, completeFnCalled, "workerCompleteFn should not be called after batch error")
	})

	t.Run("context cancellation", func(t *testing.T) {
		processed := make(chan string, 1)
		worker := WorkerFunc[string](func(ctx context.Context, v string) error {
			// make sure we wait for context cancellation
			select {
			case <-ctx.Done():
				return ctx.Err()
			case processed <- v:
				time.Sleep(50 * time.Millisecond) // ensure we're still processing when cancelled
				return ctx.Err()
			}
		})

		ctx, cancel := context.WithCancel(context.Background())
		p := New[string](1, worker).WithBatchSize(0) // disable batching for this test
		require.NoError(t, p.Go(ctx))

		p.Submit("task")

		// wait for task to start processing
		select {
		case <-processed:
		case <-time.After(time.Second):
			t.Fatal("timeout waiting for processing to start")
		}

		// ensure the task is being processed
		time.Sleep(10 * time.Millisecond)
		cancel()

		err := p.Close(context.Background())
		require.Error(t, err)
		require.ErrorIs(t, err, context.Canceled)
	})
}

func TestPool_WaitTimeAccuracy(t *testing.T) {
	for _, size := range []int{0, 1} {
		t.Run(fmt.Sprintf("measures idle time between tasks/batch size %d", size), func(t *testing.T) {
			started, first := make(chan struct{}), make(chan struct{})
			var waits [2]time.Duration
			p := NewStateful[int](1, func() Worker[int] {
				close(started)
				return WorkerFunc[int](func(ctx context.Context, v int) error {
					waits[v] = metrics.Get(ctx).GetStats().WaitTime
					if v == 0 {
						close(first)
					}
					return nil
				})
			}).WithBatchSize(size)
			require.NoError(t, p.Go(t.Context()))
			waitClosed(t, started, "worker did not start")
			time.Sleep(50 * time.Millisecond)
			p.Submit(0)
			waitClosed(t, first, "first item was not processed")
			time.Sleep(50 * time.Millisecond)
			p.Submit(1)
			require.NoError(t, p.Close(t.Context()))
			assert.Greater(t, waits[0], 35*time.Millisecond, "wait before the first item")
			assert.Greater(t, waits[1]-waits[0], 35*time.Millisecond, "wait before the second item")
		})
	}

	startIdle := func(ctx context.Context, t *testing.T) *WorkerGroup[int] {
		t.Helper()
		var started sync.WaitGroup
		started.Add(2)
		p := NewStateful[int](2, func() Worker[int] {
			started.Done()
			return WorkerFunc[int](func(context.Context, int) error { return nil })
		}).WithBatchSize(0)
		require.NoError(t, p.Go(ctx))
		started.Wait()
		return p
	}

	t.Run("counts idle time before close", func(t *testing.T) {
		p := startIdle(context.Background(), t)
		p.Submit(1)
		time.Sleep(100 * time.Millisecond)
		require.NoError(t, p.Close(context.Background()))

		stats := p.Metrics().GetStats()
		assert.Equal(t, 1, stats.Processed)
		assert.Greater(t, stats.WaitTime, 150*time.Millisecond, "one worker after its item, the other one all the time")
	})

	t.Run("counts idle time before cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		p := startIdle(ctx, t)
		time.Sleep(100 * time.Millisecond)
		cancel()
		require.ErrorIs(t, p.Wait(context.Background()), context.Canceled)
		assert.Greater(t, p.Metrics().GetStats().WaitTime, 150*time.Millisecond, "both workers all the time")
	})
}

func TestPool_InitializationTime(t *testing.T) {
	t.Run("captures initialization in maker function", func(t *testing.T) {
		initDuration := 25 * time.Millisecond

		p := NewStateful[int](1, func() Worker[int] {
			time.Sleep(initDuration) // simulate expensive initialization
			return WorkerFunc[int](func(ctx context.Context, v int) error {
				return nil
			})
		})

		require.NoError(t, p.Go(context.Background()))
		p.Submit(1)
		require.NoError(t, p.Close(context.Background()))

		stats := p.Metrics().GetStats()
		minExpectedInit := 20 * time.Millisecond // 80% of init duration
		assert.Greater(t, stats.InitTime, minExpectedInit,
			"init time (%v) should capture worker maker execution time (expected > %v)",
			stats.InitTime, minExpectedInit)
	})

	t.Run("minimal init time for stateless worker", func(t *testing.T) {
		worker := WorkerFunc[int](func(ctx context.Context, v int) error {
			return nil
		})

		p := New[int](1, worker)
		require.NoError(t, p.Go(context.Background()))
		p.Submit(1)
		require.NoError(t, p.Close(context.Background()))

		stats := p.Metrics().GetStats()
		assert.Less(t, stats.InitTime, 5*time.Millisecond,
			"stateless worker should have minimal init time")
	})
}

func TestPool_TimingUnderLoad(t *testing.T) {
	const (
		workers        = 3
		tasks          = 9
		processingTime = 10 * time.Millisecond
	)

	// create channel to track completion
	done := make(chan struct{}, tasks)

	worker := WorkerFunc[int](func(ctx context.Context, v int) error {
		start := time.Now()
		time.Sleep(processingTime)
		t.Logf("task %d processed in %v", v, time.Since(start))
		done <- struct{}{}
		return nil
	})

	p := New[int](workers, worker).WithBatchSize(0)
	require.NoError(t, p.Go(context.Background()))

	// submit all tasks
	for i := range tasks {
		p.Submit(i)
	}

	// wait for all tasks to complete
	for range tasks {
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("timeout waiting for tasks to complete")
		}
	}

	require.NoError(t, p.Close(context.Background()))
	stats := p.Metrics().GetStats()

	// verify the basic metrics are reasonable
	assert.Equal(t, tasks, stats.Processed, "all tasks should be processed")
	assert.Greater(t, stats.ProcessingTime, processingTime/2,
		"processing time should be measurable")
	assert.Less(t, stats.ProcessingTime, 5*time.Second,
		"processing time should be reasonable")

	t.Logf("Processed %d tasks with %d workers in %v (processing time %v)",
		stats.Processed, workers, stats.TotalTime, stats.ProcessingTime)
}

func TestMiddleware_Basic(t *testing.T) {

	t.Run("stateless worker  middleware", func(t *testing.T) {
		var processed atomic.Int32

		// create base worker
		worker := WorkerFunc[string](func(_ context.Context, v string) error {
			processed.Add(1)
			return nil
		})

		// middleware to count calls
		var middlewareCalls atomic.Int32
		countMiddleware := func(next Worker[string]) Worker[string] {
			return WorkerFunc[string](func(ctx context.Context, v string) error {
				middlewareCalls.Add(1)
				return next.Do(ctx, v)
			})
		}

		p := New[string](1, worker).Use(countMiddleware)
		require.NoError(t, p.Go(context.Background()))

		p.Submit("test1")
		p.Submit("test2")
		require.NoError(t, p.Close(context.Background()))

		assert.Equal(t, int32(2), processed.Load(), "base worker should process all items")
		assert.Equal(t, int32(2), middlewareCalls.Load(), "middleware should be called for all items")
	})

	t.Run("stateful worker middleware", func(t *testing.T) {
		type statefulWorker struct {
			count int
		}

		var order []string
		var mu sync.Mutex

		// create stateful worker
		maker := func() Worker[string] {
			w := &statefulWorker{}
			return WorkerFunc[string](func(_ context.Context, v string) error {
				w.count++
				mu.Lock()
				order = append(order, fmt.Sprintf("worker_%d", w.count))
				mu.Unlock()
				return nil
			})
		}

		// create simple logging middleware
		logMiddleware := func(next Worker[string]) Worker[string] {
			return WorkerFunc[string](func(ctx context.Context, v string) error {
				mu.Lock()
				order = append(order, "middleware_before")
				mu.Unlock()
				err := next.Do(ctx, v)
				mu.Lock()
				order = append(order, "middleware_after")
				mu.Unlock()
				return err
			})
		}

		p := NewStateful[string](1, maker).Use(logMiddleware)
		require.NoError(t, p.Go(context.Background()))

		p.Submit("test1")
		p.Submit("test2")
		require.NoError(t, p.Close(context.Background()))

		assert.Equal(t, []string{
			"middleware_before",
			"worker_1",
			"middleware_after",
			"middleware_before",
			"worker_2",
			"middleware_after",
		}, order, "middleware should wrap each worker call")
	})
}

func TestMiddleware_ExecutionOrder(t *testing.T) {
	var order strings.Builder
	var mu sync.Mutex

	addToOrder := func(s string) {
		mu.Lock()
		order.WriteString(s)
		mu.Unlock()
	}

	// base worker
	worker := WorkerFunc[string](func(_ context.Context, v string) error {
		addToOrder("worker->")
		return nil
	})

	// create middlewares that log their execution order
	middleware1 := func(next Worker[string]) Worker[string] {
		return WorkerFunc[string](func(ctx context.Context, v string) error {
			addToOrder("m1_before->")
			err := next.Do(ctx, v)
			addToOrder("m1_after->")
			return err
		})
	}

	middleware2 := func(next Worker[string]) Worker[string] {
		return WorkerFunc[string](func(ctx context.Context, v string) error {
			addToOrder("m2_before->")
			err := next.Do(ctx, v)
			addToOrder("m2_after->")
			return err
		})
	}

	middleware3 := func(next Worker[string]) Worker[string] {
		return WorkerFunc[string](func(ctx context.Context, v string) error {
			addToOrder("m3_before->")
			err := next.Do(ctx, v)
			addToOrder("m3_after->")
			return err
		})
	}

	// apply middlewares: middleware1, middleware2, middleware3
	p := New[string](1, worker).Use(middleware1, middleware2, middleware3)
	require.NoError(t, p.Go(context.Background()))

	p.Submit("test")
	require.NoError(t, p.Close(context.Background()))

	// expect order similar to http middleware: first added = outermost wrapper
	// first added (m1) is outermost, last added (m3) is closest to worker
	expected := "m1_before->m2_before->m3_before->worker->m3_after->m2_after->m1_after->"
	assert.Equal(t, expected, order.String(), "middleware execution order should match HTTP middleware pattern")
}

func TestMiddleware_StatefulOrder(t *testing.T) {
	var wraps atomic.Int32
	mark := func(name string) Middleware[string] {
		return func(next Worker[string]) Worker[string] {
			wraps.Add(1)
			return WorkerFunc[string](func(ctx context.Context, v string) error {
				return next.Do(ctx, v+name)
			})
		}
	}

	var got [2][]string
	p := NewStateful[string](2, func() Worker[string] {
		return WorkerFunc[string](func(ctx context.Context, v string) error {
			id := metrics.WorkerID(ctx)
			got[id] = append(got[id], v+" worker")
			return nil
		})
	}).WithChunkFn(func(v string) string { return v }).
		Use(mark(" first"), mark(" second")).Use(mark(" outer"))

	assert.Zero(t, wraps.Load())
	require.NoError(t, p.Go(t.Context()))
	for _, v := range []string{"a", "b", "a", "b"} {
		p.Submit(v)
	}
	require.NoError(t, p.Close(t.Context()))

	assert.Equal(t, int32(6), wraps.Load(), "three wrappers per worker, made once")
	a, b := "a outer first second worker", "b outer first second worker"
	assert.Equal(t, [2][]string{{a, a}, {b, b}}, got)
}

func TestMiddleware_ReusedSlice(t *testing.T) {
	mark := func(name string) Middleware[string] {
		return func(next Worker[string]) Worker[string] {
			return WorkerFunc[string](func(ctx context.Context, v string) error { return next.Do(ctx, v+name) })
		}
	}

	var got string
	worker := WorkerFunc[string](func(_ context.Context, v string) error {
		got = v
		return nil
	})
	for name, p := range map[string]*WorkerGroup[string]{
		"stateless": New[string](1, worker),
		"stateful":  NewStateful(1, func() Worker[string] { return worker }),
	} {
		t.Run(name, func(t *testing.T) {
			got = ""
			stack := []Middleware[string]{mark(" first")}
			p.Use(stack...)
			stack[0] = mark(" second")
			p.Use(stack...)

			require.NoError(t, p.Go(t.Context()))
			p.Submit("item")
			require.NoError(t, p.Close(t.Context()))
			assert.Equal(t, "item second first", got)
		})
	}
}

func TestMiddleware_ErrorHandling(t *testing.T) {
	errTest := errors.New("test error")
	var processed atomic.Int32

	// worker that fails
	worker := WorkerFunc[string](func(_ context.Context, v string) error {
		if v == "error" {
			return errTest
		}
		processed.Add(1)
		return nil
	})

	// middleware that logs errors
	var errCount atomic.Int32
	errorMiddleware := func(next Worker[string]) Worker[string] {
		return WorkerFunc[string](func(ctx context.Context, v string) error {
			err := next.Do(ctx, v)
			if err != nil {
				errCount.Add(1)
			}
			return err
		})
	}

	p := New[string](1, worker).Use(errorMiddleware)
	require.NoError(t, p.Go(context.Background()))

	p.Submit("ok")
	p.Submit("error")
	err := p.Close(context.Background())
	require.Error(t, err)
	require.ErrorIs(t, err, errTest)

	assert.Equal(t, int32(1), processed.Load(), "should process non-error item")
	assert.Equal(t, int32(1), errCount.Load(), "should count one error")
}

func TestMiddleware_Practical(t *testing.T) {
	t.Run("retry middleware", func(t *testing.T) {
		var attempts atomic.Int32

		// worker that fails first time
		worker := WorkerFunc[string](func(_ context.Context, v string) error {
			if attempts.Add(1) == 1 {
				return errors.New("temporary error")
			}
			return nil
		})

		// retry middleware
		retryMiddleware := func(maxAttempts int) Middleware[string] {
			return func(next Worker[string]) Worker[string] {
				return WorkerFunc[string](func(ctx context.Context, v string) error {
					var lastErr error
					for range maxAttempts {
						var err error
						if err = next.Do(ctx, v); err == nil {
							return nil
						}
						lastErr = err

						// wait before retry
						select {
						case <-ctx.Done():
							return ctx.Err()
						case <-time.After(time.Millisecond):
						}
					}
					return lastErr
				})
			}
		}

		p := New[string](1, worker).Use(retryMiddleware(3))
		require.NoError(t, p.Go(context.Background()))

		p.Submit("test")
		require.NoError(t, p.Close(context.Background()))

		assert.Equal(t, int32(2), attempts.Load(), "should succeed on second attempt")
	})

	t.Run("timing middleware", func(t *testing.T) {
		worker := WorkerFunc[string](func(_ context.Context, v string) error {
			time.Sleep(time.Millisecond)
			return nil
		})

		var totalTime atomic.Int64
		timingMiddleware := func(next Worker[string]) Worker[string] {
			return WorkerFunc[string](func(ctx context.Context, v string) error {
				start := time.Now()
				err := next.Do(ctx, v)
				totalTime.Add(time.Since(start).Microseconds())
				return err
			})
		}

		p := New[string](1, worker).Use(timingMiddleware)
		require.NoError(t, p.Go(context.Background()))

		p.Submit("test")
		require.NoError(t, p.Close(context.Background()))

		assert.Greater(t, totalTime.Load(), int64(1000),
			"should measure time greater than 1ms")
	})
}

func TestPool_Batch(t *testing.T) {
	for name, chunkFn := range map[string]func(int) string{
		"shared channel": nil,
		"worker channel": func(int) string { return "key" },
	} {
		t.Run("basic batching/"+name, func(t *testing.T) {
			release := make(chan struct{})
			var processed []int
			p := NewStateful[int](1, func() Worker[int] {
				<-release // keep the queued batches available for inspection
				return WorkerFunc[int](func(_ context.Context, v int) error {
					processed = append(processed, v)
					return nil
				})
			}).WithBatchSize(3).WithWorkerChanSize(8).WithChunkFn(chunkFn)
			require.NoError(t, p.Go(t.Context()))

			ch := p.sharedBatchCh
			if chunkFn != nil {
				ch = p.workerBatchCh[0]
			}
			for i := range 8 {
				p.Submit(i)
				assert.Len(t, ch, (i+1)/3, "after %d submissions", i+1)
			}
			assert.Equal(t, []int{6, 7}, p.accumulators[0])
			close(release)
			require.NoError(t, p.Close(t.Context()))
			assert.Equal(t, []int{0, 1, 2, 3, 4, 5, 6, 7}, processed)
		})
	}

	t.Run("batching with chunk function", func(t *testing.T) {
		var processed sync.Map

		worker := WorkerFunc[string](func(_ context.Context, v string) error {
			key := v[:1] // first letter is the chunk key
			val, _ := processed.LoadOrStore(key, []string{})
			items := val.([]string)
			items = append(items, v)
			processed.Store(key, items)
			return nil
		})

		p := New[string](2, worker).
			WithBatchSize(2).
			WithChunkFn(func(v string) string { return v[:1] }) // chunk by first letter

		require.NoError(t, p.Go(context.Background()))

		// submit items that should go to different workers
		items := []string{"a1", "a2", "a3", "b1", "b2", "b3"}
		for _, item := range items {
			p.Submit(item)
		}
		require.NoError(t, p.Close(context.Background()))

		// verify items are grouped by first letter
		aItems, _ := processed.Load("a")
		bItems, _ := processed.Load("b")
		assert.Len(t, aItems.([]string), 3, "should have 3 'a' items")
		assert.Len(t, bItems.([]string), 3, "should have 3 'b' items")
	})

	t.Run("error handling in batch", func(t *testing.T) {
		var processed []string
		var mu sync.Mutex

		worker := WorkerFunc[string](func(_ context.Context, v string) error {
			if strings.HasPrefix(v, "err") {
				return fmt.Errorf("error processing %s", v)
			}
			mu.Lock()
			processed = append(processed, v)
			mu.Unlock()
			return nil
		})

		// test without continue on error
		p1 := New[string](1, worker).WithBatchSize(2)
		require.NoError(t, p1.Go(context.Background()))

		p1.Submit("ok1")
		p1.Submit("err1")
		p1.Submit("ok2") // should not be processed due to error

		err := p1.Close(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "error processing err1")

		mu.Lock()
		assert.Equal(t, []string{"ok1"}, processed)
		mu.Unlock()

		// test with continue on error
		processed = nil // reset
		p2 := New[string](1, worker).WithBatchSize(2).WithContinueOnError()
		require.NoError(t, p2.Go(context.Background()))

		p2.Submit("ok3")
		p2.Submit("err2")
		p2.Submit("ok4")

		err = p2.Close(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "error processing err2")

		mu.Lock()
		assert.Equal(t, []string{"ok3", "ok4"}, processed)
		mu.Unlock()
	})

	for _, size := range []int{0, 3} {
		t.Run(fmt.Sprintf("batch metrics/size %d", size), func(t *testing.T) {
			worker := WorkerFunc[string](func(_ context.Context, v string) error {
				if strings.HasPrefix(v, "err") {
					return fmt.Errorf("error processing %s", v)
				}
				return nil
			})

			p := New[string](1, worker).WithBatchSize(size).WithContinueOnError()
			require.NoError(t, p.Go(t.Context()))
			for _, v := range []string{"ok1", "ok2", "err0", "ok3", "ok4", "err1", "ok5", "ok6", "err2"} {
				p.Submit(v)
			}
			require.EqualError(t, p.Close(t.Context()), "total errors: 3, last error: worker 0 failed: error processing err2")

			stats := p.Metrics().GetStats()
			assert.Equal(t, 6, stats.Processed)
			assert.Equal(t, 3, stats.Errors)
			assert.Positive(t, stats.ProcessingTime)
		})
	}

	t.Run("batch context cancellation", func(t *testing.T) {
		var processed []string
		var mu sync.Mutex
		var errFound atomic.Bool

		worker := WorkerFunc[string](func(ctx context.Context, v string) error {
			if ctx.Err() != nil {
				errFound.Store(true)
				return ctx.Err()
			}
			mu.Lock()
			processed = append(processed, v)
			mu.Unlock()
			return nil
		})

		p := New[string](1, worker).WithBatchSize(3).WithContinueOnError()
		require.NoError(t, p.Go(context.Background()))

		// fill batches with items to verify processing of full batches
		for i := range 6 {
			p.Submit(fmt.Sprintf("item%d", i))
			time.Sleep(10 * time.Millisecond) // allow time for processing
		}

		require.NoError(t, p.Close(context.Background()))

		// verify that full batches were processed
		mu.Lock()
		sort.Strings(processed) // sort for deterministic comparison
		t.Logf("processed items: %v", processed)
		require.NotEmpty(t, processed, "at least some items should be processed")
		require.Len(t, processed, 6, "both full batches should be processed")
		mu.Unlock()
	})
	t.Run("batch timing and ordering", func(t *testing.T) {
		var batches [][]string
		var mu sync.Mutex
		processTime := 10 * time.Millisecond

		worker := WorkerFunc[string](func(_ context.Context, v string) error {
			time.Sleep(processTime) // simulate work
			mu.Lock()
			batches = append(batches, []string{v})
			mu.Unlock()
			return nil
		})

		start := time.Now()
		p := New[string](2, worker).WithBatchSize(3)
		require.NoError(t, p.Go(context.Background()))

		// submit items with timing gap
		p.Submit("fast1")
		p.Submit("fast2")
		time.Sleep(50 * time.Millisecond)
		p.Submit("slow1")
		p.Submit("slow2")

		require.NoError(t, p.Close(context.Background()))
		elapsed := time.Since(start)

		mu.Lock()
		defer mu.Unlock()

		// verify batches are processed as expected
		assert.GreaterOrEqual(t, len(batches), 2, "should have at least 2 batches")
		totalItems := 0
		for _, batch := range batches {
			totalItems += len(batch)
		}
		assert.Equal(t, 4, totalItems, "all items should be processed")
		assert.Greater(t, elapsed, 50*time.Millisecond, "should respect timing gaps between batches")
	})

	t.Run("concurrent batch processing", func(t *testing.T) {
		const (
			numWorkers = 3
			batchSize  = 3
			totalItems = 12
		)

		var (
			batchStartTimes = make(map[int]time.Time)
			batchEndTimes   = make(map[int]time.Time)
			mu              sync.Mutex
		)

		worker := WorkerFunc[int](func(_ context.Context, v int) error {
			batchID := v / batchSize

			mu.Lock()
			if _, exists := batchStartTimes[batchID]; !exists {
				batchStartTimes[batchID] = time.Now()
			}
			mu.Unlock()

			// simulate some work
			time.Sleep(20 * time.Millisecond)

			mu.Lock()
			batchEndTimes[batchID] = time.Now()
			mu.Unlock()
			return nil
		})

		p := New[int](numWorkers, worker).WithBatchSize(batchSize)
		require.NoError(t, p.Go(context.Background()))

		// submit items
		for i := range totalItems {
			p.Submit(i)
		}
		require.NoError(t, p.Close(context.Background()))

		mu.Lock()
		defer mu.Unlock()

		// verify all batches were processed
		assert.Len(t, batchStartTimes, totalItems/batchSize, "should process all batches")

		// verify concurrent processing by checking for overlapping time ranges
		var overlapped bool
		for i := range totalItems / batchSize {
			for j := i + 1; j < totalItems/batchSize; j++ {
				// check if batch i and j overlapped in time
				if !batchEndTimes[i].Before(batchStartTimes[j]) && !batchEndTimes[j].Before(batchStartTimes[i]) {
					overlapped = true
					break
				}
			}
			if overlapped {
				break
			}
		}
		assert.True(t, overlapped, "should have overlapping batch processing times indicating concurrency")
	})
}

func TestPool_DirectModeChunking(t *testing.T) {
	var processed sync.Map

	worker := WorkerFunc[string](func(ctx context.Context, v string) error {
		wid := metrics.WorkerID(ctx)
		key := fmt.Sprintf("worker-%d", wid)
		items, _ := processed.LoadOrStore(key, []string{})
		processed.Store(key, append(items.([]string), v))
		return nil
	})

	// create pool with chunk function but no batching and  chunk by first letter
	p := New[string](2, worker).WithBatchSize(0).WithChunkFn(func(v string) string { return v[:1] })

	require.NoError(t, p.Go(context.Background()))

	// submit items that should go to different workers
	items := []string{"a1", "a2", "b1", "b2"}
	for _, item := range items {
		p.Submit(item)
	}

	require.NoError(t, p.Close(context.Background()))

	// verify items with same first letter went to the same worker
	var worker0Items, worker1Items []string
	processed.Range(func(key, value any) bool {
		items := value.([]string)
		if key.(string) == "worker-0" {
			worker0Items = items
		} else {
			worker1Items = items
		}
		return true
	})

	// all "a" items should be in one worker, all "b" in another
	require.Len(t, worker0Items, 2)
	require.Len(t, worker1Items, 2)

	firstWorkerPrefix := worker0Items[0][:1]
	for _, item := range worker0Items {
		assert.Equal(t, firstWorkerPrefix, item[:1], "items in worker 0 should have same prefix")
	}

	secondWorkerPrefix := worker1Items[0][:1]
	for _, item := range worker1Items {
		assert.Equal(t, secondWorkerPrefix, item[:1], "items in worker 1 should have same prefix")
	}

	assert.NotEqual(t, firstWorkerPrefix, secondWorkerPrefix, "workers should handle different prefixes")
}

func TestPool_PoolCompletion(t *testing.T) {
	t.Run("called once after all workers done", func(t *testing.T) {
		var workersCompleted, poolCompleteCalls atomic.Int32

		worker := WorkerFunc[string](func(_ context.Context, v string) error {
			time.Sleep(time.Millisecond) // ensure work takes some time
			workersCompleted.Add(1)
			return nil
		})

		p := New[string](3, worker).
			WithWorkerCompleteFn(func(context.Context, int, Worker[string]) error {
				return nil // worker completion should still work
			}).
			WithPoolCompleteFn(func(context.Context) error {
				poolCompleteCalls.Add(1)
				return nil
			})

		require.NoError(t, p.Go(context.Background()))

		// submit enough work for all workers
		for i := range 3 {
			p.Submit(fmt.Sprintf("test%d", i))
		}
		require.NoError(t, p.Close(context.Background()))

		assert.Equal(t, int32(3), workersCompleted.Load(),
			"all workers should process items")
		assert.Equal(t, int32(1), poolCompleteCalls.Load(),
			"pool completion callback should be called exactly once")
	})

	t.Run("pool completion error handling", func(t *testing.T) {
		errTest := errors.New("test error")
		worker := WorkerFunc[string](func(_ context.Context, _ string) error {
			return nil
		})

		p := New[string](1, worker).
			WithPoolCompleteFn(func(context.Context) error {
				return errTest
			})

		require.NoError(t, p.Go(context.Background()))
		p.Submit("test")
		err := p.Close(context.Background())
		require.Error(t, err)
		require.ErrorIs(t, err, errTest)
	})

	t.Run("pool completion with worker errors", func(t *testing.T) {
		var completeCalled atomic.Bool
		errWorker := errors.New("worker error")

		worker := WorkerFunc[string](func(_ context.Context, _ string) error {
			return errWorker
		})

		p := New[string](1, worker).
			WithPoolCompleteFn(func(context.Context) error {
				completeCalled.Store(true)
				return nil
			})

		require.NoError(t, p.Go(context.Background()))
		p.Submit("test")
		err := p.Close(context.Background())
		require.Error(t, err)
		require.ErrorIs(t, err, errWorker)
		assert.True(t, completeCalled.Load(),
			"pool completion should be called even with worker errors")
	})

	t.Run("chained pools completion order", func(t *testing.T) {
		var order []string
		var mu sync.Mutex
		addToOrder := func(s string) {
			mu.Lock()
			order = append(order, s)
			mu.Unlock()
		}

		// create two pools where first pool completion triggers second pool close
		var p2 *WorkerGroup[string]
		p1 := New[string](2, WorkerFunc[string](func(_ context.Context, _ string) error {
			addToOrder("p1 worker")
			p2.Submit("from p1")
			return nil
		})).WithPoolCompleteFn(func(ctx context.Context) error {
			addToOrder("p1 complete")
			return p2.Close(ctx)
		})

		p2 = New[string](2, WorkerFunc[string](func(_ context.Context, _ string) error {
			addToOrder("p2 worker")
			return nil
		})).WithPoolCompleteFn(func(context.Context) error {
			addToOrder("p2 complete")
			return nil
		})

		require.NoError(t, p1.Go(context.Background()))
		require.NoError(t, p2.Go(context.Background()))

		p1.Submit("test")
		require.NoError(t, p1.Close(context.Background()))

		mu.Lock()
		require.Contains(t, order, "p1 complete")
		require.Contains(t, order, "p2 complete")

		// find indices manually
		p1CompleteIdx := -1
		p2CompleteIdx := -1
		for i, s := range order {
			if s == "p1 complete" {
				p1CompleteIdx = i
			}
			if s == "p2 complete" {
				p2CompleteIdx = i
			}
		}

		assert.Greater(t, p2CompleteIdx, p1CompleteIdx,
			"p1 should complete before p2")
		mu.Unlock()
	})

	t.Run("context cancellation", func(t *testing.T) {
		var completeCalled atomic.Bool
		worker := WorkerFunc[string](func(ctx context.Context, _ string) error {
			// simulate long running work
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(50 * time.Millisecond):
				return nil
			}
		})

		ctx, cancel := context.WithCancel(context.Background())
		p := New[string](1, worker).
			WithPoolCompleteFn(func(context.Context) error {
				completeCalled.Store(true)
				return nil
			})

		require.NoError(t, p.Go(ctx))
		p.Submit("test")
		cancel() // cancel before work completes

		err := p.Close(context.Background())
		require.Error(t, err)
		require.ErrorIs(t, err, context.Canceled)
		assert.False(t, completeCalled.Load(),
			"pool completion should not be called on context cancellation")
	})

	t.Run("expired caller deadline still runs pool completion", func(t *testing.T) {
		var completeCalled atomic.Bool
		worker := WorkerFunc[string](func(ctx context.Context, _ string) error {
			<-ctx.Done()
			return ctx.Err()
		})

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		p := New[string](1, worker).
			WithPoolCompleteFn(func(context.Context) error {
				completeCalled.Store(true)
				return nil
			})

		require.NoError(t, p.Go(ctx))
		p.Submit("test")

		err := p.Close(context.Background())
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.True(t, completeCalled.Load(),
			"pool completion should be called when the caller's deadline expires")
	})

	t.Run("cancellation racing with channel close", func(t *testing.T) {
		// cancelling mid-submit makes Submit drop the rest of the items. workers may still
		// drain the closed channels before they notice the cancelled context, so the run has
		// to report the cancellation instead of looking like a clean completion.
		const iterations, items = 100, 50

		for range iterations {
			var processed atomic.Int32
			var completeCalled atomic.Bool

			ctx, cancel := context.WithCancel(context.Background())
			p := New[int](2, WorkerFunc[int](func(context.Context, int) error {
				processed.Add(1)
				return nil
			})).WithPoolCompleteFn(func(context.Context) error {
				completeCalled.Store(true)
				return nil
			})
			require.NoError(t, p.Go(ctx))

			for i := range items / 2 {
				p.Submit(i)
			}
			cancel()
			for i := items / 2; i < items; i++ {
				p.Submit(i) // dropped, the pool context is already cancelled
			}

			err := p.Close(context.Background())
			if err != nil {
				require.ErrorIs(t, err, context.Canceled)
				assert.False(t, completeCalled.Load(), "pool completion must not run on a cancelled pool")
				continue
			}
			assert.Equal(t, int32(items), processed.Load(), "nil error must mean every item was processed")
		}
	})

	t.Run("cancellation racing with channel close, continue on error", func(t *testing.T) {
		// a recorded worker error must not hide the cancellation, whichever exit the worker takes
		const iterations, items = 100, 50
		errFailed := errors.New("failed")

		for range iterations {
			var completeCalled atomic.Bool

			ctx, cancel := context.WithCancel(context.Background())
			failed := make(chan struct{})
			p := New[int](1, WorkerFunc[int](func(_ context.Context, v int) error {
				if v == 0 {
					close(failed)
					return errFailed
				}
				return nil
			})).WithContinueOnError().WithPoolCompleteFn(func(context.Context) error {
				completeCalled.Store(true)
				return nil
			})
			require.NoError(t, p.Go(ctx))

			for i := range items / 2 {
				p.Submit(i)
			}
			<-failed // the worker processes no item after the cancellation
			cancel()
			for i := items / 2; i < items; i++ {
				p.Submit(i) // dropped, the pool context is already cancelled
			}

			err := p.Close(context.Background())
			require.Error(t, err)
			require.ErrorIs(t, err, context.Canceled, "cancellation must survive the recorded worker error")
			require.ErrorIs(t, err, errFailed, "the recorded worker error must survive the cancellation")
			assert.False(t, completeCalled.Load(), "pool completion must not run on a cancelled pool")
		}
	})

	t.Run("worker error still runs pool completion", func(t *testing.T) {
		// a failing worker cancels the errgroup context, which the surviving worker sees on its
		// next select. that must not be taken for the caller cancelling the pool
		var completeCalled atomic.Bool
		var completeCtxErr error
		errFailed := errors.New("failed")

		p := New[string](2, WorkerFunc[string](func(_ context.Context, v string) error {
			if v == "fail" {
				return errFailed
			}
			return nil
		})).WithBatchSize(0).WithPoolCompleteFn(func(ctx context.Context) error {
			completeCalled.Store(true)
			completeCtxErr = ctx.Err()
			return nil
		})
		require.NoError(t, p.Go(context.Background()))

		p.Submit("ok")
		p.Submit("fail")

		<-p.ctx.Done() // the failing worker has returned and the errgroup cancelled the pool context

		// the channels are still open, so the surviving worker can only leave through wCtx.Done
		require.Eventually(t, func() bool { return p.activeWorkers.Load() == 0 }, time.Second, time.Millisecond)

		err := p.Close(context.Background())
		require.ErrorIs(t, err, errFailed)
		assert.True(t, completeCalled.Load(), "pool completion must run when the caller did not cancel")
		assert.NoError(t, completeCtxErr, "the callback must get a context it can still work with")
	})

	t.Run("caller cancellation reaches a running completion callback", func(t *testing.T) {
		// the callback runs on a context stripped of the peer worker's cancellation, so the
		// caller's own cancellation has to be bridged into it or a blocking callback never ends
		started, unblocked := make(chan struct{}), make(chan struct{})
		errFailed := errors.New("failed")

		callerCtx, cancelCaller := context.WithCancel(context.Background())
		defer cancelCaller()

		p := New[string](2, WorkerFunc[string](func(_ context.Context, v string) error {
			if v == "fail" {
				return errFailed
			}
			return nil
		})).WithBatchSize(0).WithPoolCompleteFn(func(ctx context.Context) error {
			close(started)
			<-ctx.Done()
			close(unblocked)
			return nil
		})
		require.NoError(t, p.Go(callerCtx))

		p.Submit("ok")
		p.Submit("fail")

		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("pool completion never started")
		}

		cancelCaller()

		select {
		case <-unblocked:
		case <-time.After(time.Second):
			t.Fatal("pool completion did not observe the caller cancelling")
		}

		require.ErrorIs(t, p.Close(context.Background()), errFailed)
	})

	t.Run("completion error reported alongside a worker error", func(t *testing.T) {
		// lastErr is already set on this path, the completion failure must not be swallowed
		errFailed, errComplete := errors.New("failed"), errors.New("complete failed")

		p := New[string](2, WorkerFunc[string](func(_ context.Context, v string) error {
			if v == "fail" {
				return errFailed
			}
			return nil
		})).WithBatchSize(0).WithPoolCompleteFn(func(context.Context) error { return errComplete })
		require.NoError(t, p.Go(context.Background()))

		p.Submit("ok")
		p.Submit("fail")

		err := p.Close(context.Background())
		require.ErrorIs(t, err, errFailed, "the worker error must still be reported")
		require.ErrorIs(t, err, errComplete, "the completion error must not be dropped")
	})

	t.Run("lone error is not wrapped in a join", func(t *testing.T) {
		// a single error came back as a one-element join, so errors.Unwrap on it returned nil
		errFailed, errComplete := errors.New("failed"), errors.New("complete failed")
		tests := []struct {
			name        string
			workerErr   error
			completeErr error
		}{
			{name: "worker error only", workerErr: errFailed},
			{name: "completion error only", completeErr: errComplete},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				p := New[string](1, WorkerFunc[string](func(context.Context, string) error { return tt.workerErr })).
					WithPoolCompleteFn(func(context.Context) error { return tt.completeErr })
				require.NoError(t, p.Go(context.Background()))
				p.Submit("item")

				err := p.Close(context.Background())
				require.Error(t, err)
				_, joined := err.(interface{ Unwrap() []error })
				assert.False(t, joined, "a lone error must be returned as is")
				require.Error(t, errors.Unwrap(err))
				if tt.workerErr != nil {
					require.ErrorIs(t, err, tt.workerErr)
				}
				if tt.completeErr != nil {
					require.ErrorIs(t, err, tt.completeErr)
				}
			})
		}
	})

	t.Run("peer error landing during completion does not cancel it", func(t *testing.T) {
		// a failing worker counts itself out before its error reaches the errgroup, so the last
		// worker can start completion on a live pool context that the peer's error then cancels.
		// drives finishWorker directly, as nothing outside it can hold the peer in that window
		type ctxKey struct{}
		errPeer, errCaller := errors.New("peer failed"), errors.New("caller stopped")
		started, check, checked := make(chan struct{}), make(chan struct{}), make(chan struct{})
		var afterPeerErr, afterCallerCause error
		var value any

		p := New[string](1, WorkerFunc[string](func(context.Context, string) error { return nil })).
			WithPoolCompleteFn(func(ctx context.Context) error {
				close(started)
				<-check
				afterPeerErr, value = ctx.Err(), ctx.Value(ctxKey{})
				close(checked)
				<-ctx.Done()
				afterCallerCause = context.Cause(ctx)
				return nil
			})
		callerCtx, callerCancel := context.WithCancelCause(context.Background())
		defer callerCancel(nil)
		p.callerCtx = callerCtx
		p.activeWorkers.Store(1)
		workerCtx, peerFailed := context.WithCancelCause(context.WithValue(callerCtx, ctxKey{}, "worker"))
		defer peerFailed(nil)

		done := make(chan error, 1)
		go func() { done <- p.finishWorker(workerCtx, 0, p.worker, nil, 0) }()
		waitClosed(t, started, "pool completion never started")
		peerFailed(errPeer)
		close(check)
		waitClosed(t, checked, "pool completion never checked its context")
		callerCancel(errCaller)

		require.NoError(t, <-done)
		assert.NoError(t, afterPeerErr, "a peer error must not cancel a running completion callback")
		assert.Equal(t, "worker", value, "the callback must keep the worker context's values")
		assert.ErrorIs(t, afterCallerCause, errCaller, "the callback context must carry the caller's cause")
	})

	t.Run("completion keeps the caller's deadline", func(t *testing.T) {
		for _, fail := range []bool{false, true} {
			t.Run(fmt.Sprintf("worker error %v", fail), func(t *testing.T) {
				errFailed := errors.New("failed")
				var gotDeadline, hasDeadline atomic.Bool
				callerCtx, cancel := context.WithTimeout(context.Background(), time.Minute)
				defer cancel()
				want, _ := callerCtx.Deadline()

				p := New[string](2, WorkerFunc[string](func(context.Context, string) error {
					if fail {
						return errFailed
					}
					return nil
				})).WithBatchSize(0).WithPoolCompleteFn(func(ctx context.Context) error {
					dl, ok := ctx.Deadline()
					hasDeadline.Store(ok)
					gotDeadline.Store(dl.Equal(want))
					return nil
				})
				require.NoError(t, p.Go(callerCtx))
				p.Submit("item")

				err := p.Close(context.Background())
				if fail {
					require.ErrorIs(t, err, errFailed)
				} else {
					require.NoError(t, err)
				}
				assert.True(t, hasDeadline.Load(), "the callback must see the caller's deadline")
				assert.True(t, gotDeadline.Load(), "the deadline must be the caller's")
			})
		}
	})
}

func TestPool_ChainedBatching(t *testing.T) {
	var p1, p2, p3 *WorkerGroup[int]
	var stage1, stage2, stage3 atomic.Int32

	// first stage multiplies by 2
	p1 = New[int](2, WorkerFunc[int](func(_ context.Context, v int) error {
		stage1.Add(1)
		p2.Send(v * 2)
		return nil
	})).WithBatchSize(3).WithPoolCompleteFn(func(ctx context.Context) error {
		return p2.Close(ctx)
	})

	// second stage multiplies by 3
	p2 = New[int](2, WorkerFunc[int](func(_ context.Context, v int) error {
		stage2.Add(1)
		p3.Send(v * 3)
		return nil
	})).WithBatchSize(3).WithPoolCompleteFn(func(ctx context.Context) error {
		return p3.Close(ctx)
	})

	// final stage just counts
	var results []int
	var mu sync.Mutex

	p3 = New[int](2, WorkerFunc[int](func(_ context.Context, v int) error {
		stage3.Add(1)
		mu.Lock()
		results = append(results, v)
		mu.Unlock()
		return nil
	})).WithBatchSize(3)

	require.NoError(t, p1.Go(context.Background()))
	require.NoError(t, p2.Go(context.Background()))
	require.NoError(t, p3.Go(context.Background()))

	// submit items
	inputCount := 100
	for i := range inputCount {
		p1.Submit(i)
	}
	require.NoError(t, p1.Close(context.Background()))

	// verify counts match
	assert.Equal(t, int32(inputCount), stage1.Load(), "stage1 should process all inputs")
	assert.Equal(t, int32(inputCount), stage2.Load(), "stage2 should process all items from stage1")
	assert.Equal(t, int32(inputCount), stage3.Load(), "stage3 should process all items from stage2")

	mu.Lock()
	assert.Len(t, results, inputCount, "should have same number of results as inputs")
	mu.Unlock()
}

func TestPool_HeavyBatching(t *testing.T) {
	const items = 1000
	var seen [items]atomic.Int32
	worker := WorkerFunc[int](func(_ context.Context, v int) error {
		seen[v].Add(1)
		return nil
	})

	p := New[int](3, worker).WithBatchSize(10)
	require.NoError(t, p.Go(t.Context()))
	for i := range items {
		p.Submit(i)
	}
	require.NoError(t, p.Close(t.Context()))

	for i := range items {
		require.Equal(t, int32(1), seen[i].Load(), "item %d", i)
	}
}

func TestPool_BatchedSend(t *testing.T) {
	var p1, p2 *WorkerGroup[int]
	var stage1, stage2 atomic.Int32
	var processed sync.Map

	// first pool submits to second
	p1 = New[int](2, WorkerFunc[int](func(_ context.Context, v int) error {
		stage1.Add(1)
		time.Sleep(time.Duration(rand.Intn(100)) * time.Microsecond)
		p2.Send(v)
		return nil
	})).WithBatchSize(10).WithPoolCompleteFn(func(ctx context.Context) error {
		return p2.Close(ctx)
	})

	// second pool just counts
	p2 = New[int](2, WorkerFunc[int](func(_ context.Context, v int) error {
		stage2.Add(1)
		time.Sleep(time.Duration(rand.Intn(100)) * time.Microsecond)
		if _, loaded := processed.LoadOrStore(v, true); loaded {
			t.Errorf("value %d processed more than once", v)
		}
		return nil
	})).WithBatchSize(10)

	require.NoError(t, p1.Go(context.Background()))
	require.NoError(t, p2.Go(context.Background()))

	const items = 1000
	for i := range items {
		p1.Submit(i)
	}
	require.NoError(t, p1.Close(context.Background()))

	// count unique processed items
	var uniqueProcessed int
	processed.Range(func(_, _ any) bool {
		uniqueProcessed++
		return true
	})

	t.Logf("Stage1: %d, Stage2: %d, Unique: %d",
		stage1.Load(), stage2.Load(), uniqueProcessed)
	assert.Equal(t, items, uniqueProcessed, "should process each item exactly once")
	assert.Equal(t, int32(items), stage1.Load(), "stage1 count should match input")
	assert.Equal(t, int32(items), stage2.Load(), "stage2 count should match input")
}

func TestPool_DoubleGoActivation(t *testing.T) {
	worker := WorkerFunc[int](func(context.Context, int) error { return nil })
	p := New[int](2, worker)

	require.NoError(t, p.Go(context.Background()))

	// second Go() call should return error
	err := p.Go(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "already activated")

	require.NoError(t, p.Close(context.Background()))
}

func TestPool_NegativeBatchSize(t *testing.T) {
	var processed atomic.Int32
	worker := WorkerFunc[int](func(context.Context, int) error {
		processed.Add(1)
		return nil
	})

	// negative batch size should be treated as 0 (direct mode, no batching)
	p := New[int](2, worker).WithBatchSize(-1)
	require.NoError(t, p.Go(context.Background()))

	p.Submit(1)
	p.Submit(2)
	p.Submit(3)

	require.NoError(t, p.Close(context.Background()))
	assert.Equal(t, int32(3), processed.Load(), "all items should be processed")
}

func TestPool_CloseRespectsContextTimeout(t *testing.T) {
	started := make(chan struct{})
	worker := WorkerFunc[int](func(ctx context.Context, v int) error {
		close(started)
		<-ctx.Done() // block until pool context is cancelled
		return ctx.Err()
	})

	// t.Context() is cancelled when test ends, ensuring worker cleanup
	p := New[int](1, worker).WithBatchSize(0)
	require.NoError(t, p.Go(t.Context()))
	p.Submit(1)

	<-started // wait for worker to start processing

	// close with short timeout - should return timeout error, not hang
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	err := p.Close(ctx)
	require.Error(t, err)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestPool_WaitRespectsContextTimeout(t *testing.T) {
	started := make(chan struct{})
	worker := WorkerFunc[int](func(ctx context.Context, v int) error {
		close(started)
		<-ctx.Done() // block until pool context is cancelled
		return ctx.Err()
	})

	// t.Context() is cancelled when test ends, ensuring worker cleanup
	p := New[int](1, worker).WithBatchSize(0)
	require.NoError(t, p.Go(t.Context()))
	p.Submit(1)

	<-started // wait for worker to start processing

	// wait with short timeout - should return timeout error, not hang
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	err := p.Wait(ctx)
	require.Error(t, err)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestPool_CloseWithCancelledContext(t *testing.T) {
	worker := WorkerFunc[int](func(context.Context, int) error { return nil })
	p := New[int](1, worker)
	require.NoError(t, p.Go(context.Background()))

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // pre-cancel

	err := p.Close(ctx)
	require.ErrorIs(t, err, context.Canceled)
}

func TestPool_CloseFlushDoesNotDeadlock(t *testing.T) {
	// worker that fails immediately, causing workers to exit
	worker := WorkerFunc[int](func(ctx context.Context, v int) error {
		return errors.New("fail immediately")
	})

	p := New[int](1, worker).WithBatchSize(10)
	require.NoError(t, p.Go(context.Background()))

	// submit items but don't fill batch - these sit in accumulator
	for i := range 5 {
		p.Submit(i)
	}

	// close with timeout - flushes the batch, the worker fails on it and Close returns
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	err := p.Close(ctx)
	// expect error (either from worker failure or timeout), but not hang
	require.Error(t, err)
}

func TestPool_WaitAfterInterruptedClose(t *testing.T) {
	const lost = "failed to flush remaining items: context canceled"
	tbl := []struct {
		name             string
		batchSize, items int
		continueOnError  bool
		fail             bool // the first item fails
		failComplete     bool // the worker completion callback fails
		stopFirst        bool // the pool stops before Close
		err              string
		processed        int32
	}{
		{name: "partial batch", batchSize: 10, items: 7, err: lost},
		{name: "partial batch after a full one", batchSize: 5, items: 7, processed: 5, err: lost},
		{name: "partial batch, continue on error", batchSize: 5, items: 7, processed: 5, continueOnError: true, fail: true,
			err: "total errors: 1, last error: worker 0 failed: failed\n" + lost},
		{name: "partial batch, pool stopped by an error after Close", batchSize: 5, items: 7, processed: 1, fail: true,
			err: "total errors: 1, last error: worker 0 failed: failed\n" + lost},
		{name: "partial batch, failed completion", batchSize: 5, items: 7, processed: 5, failComplete: true,
			err: "total errors: 0, last error: complete worker func for 0 failed: failed\n" + lost},
		{name: "partial batch, pool stopped by an error", batchSize: 5, items: 7, processed: 1, fail: true, stopFirst: true,
			err: "total errors: 1, last error: worker 0 failed: failed"},
		{name: "partial batch, pool canceled", batchSize: 10, items: 7, stopFirst: true, err: "total errors: 0, last error: context canceled"},
		{name: "no partial batch", batchSize: 5, items: 5, processed: 5},
		{name: "no items", batchSize: 5},
		{name: "no batches", batchSize: 0, items: 5, processed: 5},
	}
	for _, tt := range tbl {
		t.Run(tt.name, func(t *testing.T) {
			failed := errors.New("failed")
			release := make(chan struct{})
			var processed atomic.Int32
			p := New[int](1, WorkerFunc[int](func(context.Context, int) error {
				<-release
				if processed.Add(1) == 1 && tt.fail {
					return failed
				}
				return nil
			})).WithBatchSize(tt.batchSize).WithWorkerChanSize(5).WithWorkerCompleteFn(func(context.Context, int, Worker[int]) error {
				if tt.failComplete {
					return failed
				}
				return nil
			})
			if tt.continueOnError {
				p.WithContinueOnError()
			}
			poolCtx, cancelPool := context.WithCancel(context.Background())
			defer cancelPool()
			require.NoError(t, p.Go(poolCtx))
			for i := range tt.items {
				p.Submit(i)
			}

			if tt.stopFirst {
				if tt.fail {
					close(release)
				} else {
					cancelPool()
				}
				<-p.ctx.Done()
			}
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			require.Equal(t, context.Canceled, p.Close(ctx))
			if !tt.stopFirst {
				close(release)
			}

			for range 2 { // the same result for every caller
				err := p.Wait(context.Background())
				if tt.err == "" {
					require.NoError(t, err)
					continue
				}
				require.EqualError(t, err, tt.err)
				if tt.fail || tt.failComplete {
					require.ErrorIs(t, err, failed)
				}
			}
			assert.Equal(t, tt.processed, processed.Load())
		})
	}
}

func TestPool_CloseInterruptedDuringCompletionOfFailedPool(t *testing.T) {
	submitted, completing, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	p := New[int](1, WorkerFunc[int](func(context.Context, int) error {
		<-submitted
		return errors.New("failed")
	})).WithBatchSize(2).WithPoolCompleteFn(func(context.Context) error {
		close(completing)
		<-release
		return nil
	})
	require.NoError(t, p.Go(context.Background()))
	for i := range 3 {
		p.Submit(i)
	}
	close(submitted)
	<-completing

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.Equal(t, context.Canceled, p.Close(ctx))
	close(release)
	require.EqualError(t, p.Wait(context.Background()), "total errors: 1, last error: worker 0 failed: failed")
}

func TestPool_WaitAfterCloseTimeout(t *testing.T) {
	tbl := []struct {
		name  string
		items int // one batch of two items is with the worker, the channel has room for one more
		err   string
	}{
		{name: "last batch waits for room", items: 5, err: "failed to flush remaining items: context deadline exceeded"},
		{name: "last batch is queued", items: 3},
	}
	for _, tt := range tbl {
		t.Run(tt.name, func(t *testing.T) {
			started, release := make(chan struct{}), make(chan struct{})
			var processed atomic.Int32
			p := New[int](1, WorkerFunc[int](func(_ context.Context, v int) error {
				if v == 0 {
					close(started)
				}
				<-release
				processed.Add(1)
				return nil
			})).WithBatchSize(2).WithWorkerChanSize(1)
			require.NoError(t, p.Go(context.Background()))
			for i := range tt.items {
				p.Submit(i)
			}
			<-started

			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			require.Equal(t, context.DeadlineExceeded, p.Close(ctx))
			close(release)

			err := p.Wait(context.Background())
			if tt.err == "" {
				require.NoError(t, err)
				assert.Equal(t, int32(tt.items), processed.Load())
				return
			}
			require.EqualError(t, err, tt.err)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			assert.Equal(t, int32(tt.items-1), processed.Load())
		})
	}
}

func TestPool_WorkerCompleteFnErrorWithExistingError(t *testing.T) {
	workerErr := errors.New("worker error")
	completeErr := errors.New("complete callback error")

	worker := WorkerFunc[int](func(context.Context, int) error {
		return workerErr
	})

	var completeCalled atomic.Bool
	p := New[int](1, worker).
		WithContinueOnError().
		WithWorkerCompleteFn(func(context.Context, int, Worker[int]) error {
			completeCalled.Store(true)
			return completeErr
		})

	require.NoError(t, p.Go(context.Background()))
	p.Submit(1)
	err := p.Close(context.Background())

	// with continueOnError, we expect to get an error
	require.Error(t, err)
	// worker complete function should have been called
	assert.True(t, completeCalled.Load(), "worker complete function should be called")
}

func TestPool_WorkerCompleteFnAfterStop(t *testing.T) {
	workerErr := errors.New("worker error")

	t.Run("another worker failed", func(t *testing.T) {
		for range 100 { // the select of the other worker picks between a canceled context and closed channels
			var completed, poolCompleted atomic.Int32
			taken := make(chan struct{})
			var p *WorkerGroup[string]
			p = New[string](2, WorkerFunc[string](func(ctx context.Context, v string) error {
				if v == "fail" {
					<-taken
					<-p.sharedCh // empty now, so it returns when Close closes the channels
					<-p.sharedBatchCh
					return workerErr
				}
				close(taken)
				<-ctx.Done()
				return nil
			})).WithBatchSize(0).WithWorkerCompleteFn(func(context.Context, int, Worker[string]) error {
				completed.Add(1)
				return nil
			}).WithPoolCompleteFn(func(context.Context) error {
				poolCompleted.Add(1)
				return nil
			})
			require.NoError(t, p.Go(t.Context()))
			p.Submit("fail")
			p.Submit("wait")
			require.ErrorIs(t, p.Close(t.Context()), workerErr)
			require.Zero(t, completed.Load(), "called after an error")
			require.Equal(t, int32(1), poolCompleted.Load(), "the pool callback runs once in any case")
		}
	})

	t.Run("caller canceled", func(t *testing.T) {
		worker := WorkerFunc[string](func(context.Context, string) error { return nil })
		for _, continueOnError := range []bool{false, true} {
			called := false
			p := New[string](1, worker).WithWorkerCompleteFn(func(context.Context, int, Worker[string]) error {
				called = true
				return nil
			})
			if continueOnError {
				p.WithContinueOnError()
			}
			ctx, cancel := context.WithCancel(t.Context())
			require.NoError(t, p.Go(ctx))
			require.NoError(t, p.Close(t.Context()))
			require.True(t, called)

			// canceled between the check of the caller's context and the callback
			called = false
			cancel()
			err := p.finishWorker(p.ctx, 0, worker, nil, 0)
			assert.Equal(t, continueOnError, called)
			if continueOnError {
				require.NoError(t, err)
				continue
			}
			require.ErrorIs(t, err, context.Canceled, "the skipped callback has to be reported")
		}
	})
}

// waitClosed fails the test if ch is not closed within a second
func waitClosed(t *testing.T, ch <-chan struct{}, msg string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(time.Second):
		t.Fatal(msg)
	}
}

// submitContext signals when Submit asks for Done for the last time, which is in the select that sends.
type submitContext struct {
	context.Context
	checks  atomic.Int32 // left before the signal
	sending chan struct{}
}

func (c *submitContext) Done() <-chan struct{} {
	if c.checks.Add(-1) == 0 {
		close(c.sending)
	}
	return c.Context.Done()
}

func TestPool_SubmitAfterCancel(t *testing.T) {
	key := func(int) string { return "key" }
	for _, tt := range []struct {
		name      string
		batchSize int
		chunkFn   func(int) string
	}{
		{"shared channel", 0, nil},
		{"worker channel", 0, key},
		{"shared batch channel", 2, nil},
		{"worker batch channel", 2, key},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			started, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			p := New[int](1, WorkerFunc[int](func(_ context.Context, v int) error {
				if v == 0 {
					close(started)
					<-release
				}
				return nil
			})).WithBatchSize(tt.batchSize).WithChunkFn(tt.chunkFn)
			require.NoError(t, p.Go(ctx))

			size := max(1, tt.batchSize)
			for i := range size {
				p.Submit(i)
			}
			waitClosed(t, started, "worker did not start")

			for range size { // fill the channel
				p.Submit(1)
			}
			if tt.batchSize == 2 {
				p.Submit(2) // the next item completes the batch
			}

			sending, done := make(chan struct{}), make(chan struct{})
			submitCtx := &submitContext{Context: p.ctx, sending: sending}
			submitCtx.checks.Store(2)
			p.ctx = submitCtx
			go func() {
				defer close(done)
				p.Submit(3)
			}()
			waitClosed(t, sending, "Submit did not get to the send")
			select {
			case <-done:
				t.Fatal("submitted to a full channel")
			default:
			}
			cancel()
			waitClosed(t, done, "Submit still waits after the context is canceled")
			unblock()
			require.ErrorIs(t, p.Close(t.Context()), context.Canceled)
		})
	}
}

func TestPool_CancelInWorkerCompletion(t *testing.T) {
	for _, continueOnError := range []bool{false, true} {
		t.Run(fmt.Sprintf("continue on error %v", continueOnError), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			p := New[string](1, WorkerFunc[string](func(context.Context, string) error { return nil })).
				WithWorkerCompleteFn(func(context.Context, int, Worker[string]) error {
					cancel()
					return nil
				}).
				WithPoolCompleteFn(func(context.Context) error {
					t.Error("pool completion called after the cancellation")
					return nil
				})
			if continueOnError {
				p.WithContinueOnError()
			}
			require.NoError(t, p.Go(ctx))
			p.Submit("test")
			require.EqualError(t, p.Close(context.Background()), "total errors: 0, last error: context canceled")
		})
	}
}
