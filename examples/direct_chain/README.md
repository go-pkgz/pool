# Pool Chain Processing (direct) - Example

This example demonstrates how to chain multiple worker pools using [go-pkgz/pool](https://github.com/go-pkgz/pool) package to create a concurrent processing pipeline. Pools directly submit data to the next stage, with a collector only at the final stage to gather results.

## Key Concepts

1. Pool Chaining:
   - Pools directly reference and send to the next pool
   - Single collector at the end of chain
   - Each stage processes independently
   - Type-safe data transformation between stages

2. Data Flow:
   - Input strings -> count 'a's -> multiply by 10 -> square
   - Each stage has its own worker pool
   - Final collector gathers results
   - Processing time tracked at each stage

## Implementation Details

The example shows three key patterns:

1. Pool Declaration and Cross-References:
   ```go
   var pCounter *pool.WorkerGroup[stringData]
   var pMulti *pool.WorkerGroup[countData]
   var pSquares *pool.WorkerGroup[multipliedData]
   collector := pool.NewCollector[finalData](ctx, 10)
   ```

2. Direct Pool Submission:
   ```go
   pCounter = pool.New[stringData](2, pool.WorkerFunc[stringData](
       func(_ context.Context, d stringData) error {
           count := strings.Count(d.data, "a")
           if count > 2 {
               pMulti.Send(countData{...}) // direct submission to next pool, thread safe version of Submit
           }
           return nil
       }))
   ```

3. Pipeline Coordination:
   ```go
   // each pool closes the next one when all its workers are done
   pCounter.WithPoolCompleteFn(func(ctx context.Context) error {
       return pMulti.Close(ctx)
   })
   pMulti.WithPoolCompleteFn(func(ctx context.Context) error {
       return pSquares.Close(ctx)
   })
   pSquares.WithPoolCompleteFn(func(ctx context.Context) error {
       collector.Close()
       return nil
   })
   ```

## Data Flow Types

```go
stringData {          countData {          multipliedData {        finalData {
    idx  int             idx   int            idx   int              idx    int
    data string          count int            value int              result int
    ts   time.Time       ts    time.Time      ts    time.Time
}                     }                     }                      }
```

## Features

- Batch processing (size=3) in each pool
- Filtering capabilities (count > 2)
- Processing time tracking
- Independent worker counts per stage
- Built-in metrics collection
- Simulated processing delays

## Example Output

```
counted 'a' in "alabama" -> 4, duration: 123ms
multiplied: 4 -> 40 (src: "alabama", processing time: 234ms)
squared: 40 -> 1600 (src: "alabama", processing time: 345ms)

Pool metrics:
counter: [processed:1400, rate:2229.1/s, avg_latency:0s, proc:559ms, wait:7ms, init:0s, total:628ms, utilization:98.8%]
multiplier: [processed:1100, rate:1751.6/s, avg_latency:1ms, proc:596ms, wait:13ms, init:0s, total:628ms, utilization:97.9%]
squares: [processed:1100, rate:1751.6/s, avg_latency:1ms, proc:576ms, wait:520ms, init:0s, total:628ms, utilization:52.5%]
```

## Usage

```go
inputStrings = []string{"alabama", "california", "canada", "australia"} // workers log the strings from this global
res, err := ProcessStrings(context.Background(), inputStrings)
```

## Important Notes

- Pools must be declared before creation to allow cross-references
- Each stage can filter data (skip items)
- Send can be done directly from workers
- Close() propagates through the chain
- Single collector simplifies result gathering
- Batch size optimizes throughput
- Processing time tracked through pipeline

This simplified version demonstrates essential patterns for building concurrent processing pipelines while maintaining clean and efficient code structure.