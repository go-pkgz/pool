// Example collectors_chain demonstrates multi-stage pipeline using collectors for
// coordination between pools. Each stage has independent scaling and uses iterator-based
// streaming for type-safe data transformation between pools.
package main

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"time"

	"github.com/go-pkgz/pool"
)

// data types for each stage of processing pipeline.
// each pool transforms data from its input type to output type.
type stringData struct {
	idx int       // index in the input array
	ts  time.Time // timestamp to track processing duration
}

type countData struct {
	idx   int
	count int
	ts    time.Time
}

type multipliedData struct {
	idx   int
	value int
	ts    time.Time
}

type finalData struct {
	idx    int
	result int
}

// counterPool demonstrates the first stage of processing.
// each pool type embeds WorkerGroup to handle concurrent processing and Collector to gather results.
type counterPool struct {
	*pool.WorkerGroup[stringData] // worker group processes stringData
	*pool.Collector[countData]    // collector gathers countData
}

// newCounterPool creates a pool that counts 'a' chars in strings.
// demonstrates pool construction pattern: collector -> worker -> pool.
func newCounterPool(ctx context.Context, workers int, inputs []string) *counterPool {
	collector := pool.NewCollector[countData](ctx, workers) // collector to gather results, buffer size == workers
	p := pool.New[stringData](workers, pool.WorkerFunc[stringData](func(_ context.Context, n stringData) error {
		time.Sleep(time.Duration(rand.Intn(5)) * time.Millisecond) // simulate heavy work
		count := strings.Count(inputs[n.idx], "a")
		if count > 2 {
			// demonstrates filtering: only strings with >2 'a's passed to the next stage
			collector.Submit(countData{idx: n.idx, count: count, ts: n.ts})
		}
		fmt.Printf("counted 'a' in %q -> %d, duration: %v\n", inputs[n.idx], count, time.Since(n.ts))
		return nil
	}))
	return &counterPool{WorkerGroup: p.WithBatchSize(3), Collector: collector}
}

type multiplierPool struct {
	*pool.WorkerGroup[countData]
	*pool.Collector[multipliedData]
}

func newMultiplierPool(ctx context.Context, workers int, inputs []string) *multiplierPool {
	collector := pool.NewCollector[multipliedData](ctx, workers)
	p := pool.New[countData](workers, pool.WorkerFunc[countData](func(_ context.Context, n countData) error {
		time.Sleep(time.Duration(rand.Intn(5)) * time.Millisecond)
		multiplied := n.count * 10 // transform data: multiply by 10
		fmt.Printf("multiplied: %d -> %d (src: %q, processing time: %v)\n",
			n.count, multiplied, inputs[n.idx], time.Since(n.ts))
		collector.Submit(multipliedData{idx: n.idx, value: multiplied, ts: n.ts})
		return nil
	}))
	return &multiplierPool{WorkerGroup: p.WithBatchSize(3), Collector: collector}
}

type squarePool struct {
	*pool.WorkerGroup[multipliedData]
	*pool.Collector[finalData]
}

func newSquarePool(ctx context.Context, workers int, inputs []string) *squarePool {
	collector := pool.NewCollector[finalData](ctx, workers)
	p := pool.New[multipliedData](workers, pool.WorkerFunc[multipliedData](func(_ context.Context, n multipliedData) error {
		squared := n.value * n.value
		fmt.Printf("squared: %d -> %d (src: %q, processing time: %v)\n",
			n.value, squared, inputs[n.idx], time.Since(n.ts))
		time.Sleep(time.Duration(rand.Intn(5)) * time.Millisecond)
		collector.Submit(finalData{idx: n.idx, result: squared})
		return nil
	}))
	return &squarePool{WorkerGroup: p.WithBatchSize(3), Collector: collector}
}

// ProcessStrings demonstrates chaining multiple pools together to create a processing pipeline.
// Each pool runs concurrently and processes items as they become available from the previous stage.
func ProcessStrings(ctx context.Context, inputs []string) ([]finalData, error) {
	inputs = slices.Clone(inputs) // workers may still read it after a cancellation made this function return

	// create all pools before starting any processing
	counter := newCounterPool(ctx, 2, inputs)
	multiplier := newMultiplierPool(ctx, 4, inputs)
	squares := newSquarePool(ctx, 4, inputs)

	// start all pools' workers
	// this is non-blocking operation, workers will start processing as soon as items are submitted
	if err := errors.Join(counter.Go(ctx), multiplier.Go(ctx), squares.Go(ctx)); err != nil {
		return nil, fmt.Errorf("failed to start pools: %w", err)
	}

	closeErrs := make(chan error, 3) // one error per pool, buffered to not block after an early return

	// first goroutine feeds input data into the pipeline
	// we use a goroutine to simulate a real-world scenario where data is coming from an external source
	go func() {
		for i := range inputs {
			fmt.Printf("submitting: %q\n", inputs[i])
			counter.WorkerGroup.Submit(stringData{idx: i, ts: time.Now()})
			time.Sleep(time.Duration(rand.Intn(3)) * time.Millisecond)
		}
		// close pool and collector when all inputs are submitted. pools are closed without the cancellation of ctx,
		// as Close has to wait for all workers: one submitting to a closed collector panics
		closeErrs <- counter.WorkerGroup.Close(context.WithoutCancel(ctx))
		counter.Collector.Close()
	}()

	// organize pipes between pools
	// we use goroutines to communicate between pools in a non-blocking way
	go func() {
		// pipe from counter to multiplier using collector's iterator
		for v, err := range counter.Iter() { // iter will stop on completion of counter pool
			if err != nil { // canceled, reported by the iterator of the last pool too
				break
			}
			multiplier.WorkerGroup.Submit(v)
		}
		closeErrs <- multiplier.WorkerGroup.Close(context.WithoutCancel(ctx))
		multiplier.Collector.Close()
	}()

	go func() {
		// pipe from multiplier to squares
		for v, err := range multiplier.Iter() { // iter will stop on completion of multiplier pool
			if err != nil {
				break
			}
			squares.WorkerGroup.Submit(v)
		}
		closeErrs <- squares.WorkerGroup.Close(context.WithoutCancel(ctx))
		squares.Collector.Close()
	}()

	// collect final results until all work is done
	results := make([]finalData, 0, len(inputs))
	// iter will stop on completion of squares pool which is the last in the chain
	// this is a blocking operation and will return when all pools are done
	// we don't need to wait for each pool to finish explicitly, the iter handles it
	for v, err := range squares.Iter() {
		if err != nil {
			return nil, fmt.Errorf("failed to collect results: %w", err)
		}
		results = append(results, v)
	}
	// the iterator reports a cancellation only, a failed worker is reported by Close of its pool
	if err := errors.Join(<-closeErrs, <-closeErrs, <-closeErrs); err != nil {
		return nil, fmt.Errorf("failed to process: %w", err)
	}

	// print metrics showing how each pool performed
	fmt.Printf("\nmetrics:\ncounter: %s\nmultiplier: %s\nsquares: %s\n",
		counter.Metrics().GetStats(), multiplier.Metrics().GetStats(), squares.Metrics().GetStats())
	return results, nil
}

func main() {
	inputs := []string{
		"banana",
		"alabama",
		"california",
		"canada",
		"australia",
		"alaska",
		"arkansas",
		"arizona",
		"abracadabra",
		"bandanna",
		"barbarian",
		"antarctica",
		"arctic",
		"baccarat",
	}

	res, err := ProcessStrings(context.Background(), inputs)
	if err != nil {
		panic(err)
	}
	fmt.Println("\nFinal results:")
	for _, v := range res {
		fmt.Printf("src: %q, squared a-count: %d\n", inputs[v.idx], v.result)
	}
	fmt.Printf("\nTotal: %d", len(res))
}
