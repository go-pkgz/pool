// Example parallel_files demonstrates chunk-based file processing with stateful workers.
// Each worker maintains local word counts with custom metrics tracking (long vs short words).
// Worker completion callbacks merge results from per-worker state.
package main

import (
	"bufio"
	"bytes"
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/go-pkgz/pool"
	"github.com/go-pkgz/pool/metrics"
)

// chunk represents a piece of file to process
type chunk struct {
	data []byte
}

// fileWorker counts words in chunks
type fileWorker struct {
	words     map[string]int
	byteCount int64
}

// Do implements pool.Worker interface
func (w *fileWorker) Do(ctx context.Context, c chunk) error {
	scanner := bufio.NewScanner(strings.NewReader(string(c.data)))
	scanner.Split(bufio.ScanWords)
	m := metrics.Get(ctx)
	for scanner.Scan() {
		word := strings.ToLower(strings.Trim(scanner.Text(), ".,!?()[]{}\"';:"))
		if len(word) > 3 {
			w.words[word]++
			m.Inc("long words")
		} else {
			m.Inc("short words")
		}
	}
	w.byteCount += int64(len(c.data))
	return scanner.Err()
}

func main() {
	var (
		dir      = flag.String("dir", ".", "directory to process")
		workers  = flag.Int("workers", 4, "number of workers")
		pattern  = flag.String("pattern", "*.txt", "file pattern to match")
		topWords = flag.Int("top", 10, "number of top words to show")
	)
	flag.Parse()
	*workers = max(*workers, 1) // the pool has at least one worker, and the collector needs a place for its result

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	collector := pool.NewCollector[fileWorker](ctx, *workers)

	p := pool.NewStateful[chunk](*workers, func() pool.Worker[chunk] {
		return &fileWorker{words: make(map[string]int)} // create new worker with empty words map
	})

	// set batch size and complete function
	p = p.WithBatchSize(100).WithWorkerCompleteFn(func(_ context.Context, _ int, w pool.Worker[chunk]) error {
		collector.Submit(*w.(*fileWorker))
		return nil
	})

	// start pool processing
	if err := p.Go(ctx); err != nil {
		log.Printf("failed to start pool: %v", err)
		return
	}

	// process files
	err := filepath.Walk(*dir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		matched, matchErr := filepath.Match(*pattern, filepath.Base(path))
		if matchErr != nil || !matched {
			return matchErr
		}

		file, err := os.Open(path)
		if err != nil {
			return fmt.Errorf("failed to open %s: %w", path, err)
		}
		defer file.Close()

		buffer := make([]byte, 32*1024)
		var tail []byte // start of a word that may continue in the next read
		for {
			n, err := file.Read(buffer)
			if err == io.EOF {
				break
			}
			if err != nil {
				return fmt.Errorf("error reading %s: %w", path, err)
			}

			data := slices.Concat(tail, buffer[:n])
			end := bytes.LastIndexFunc(data, unicode.IsSpace)
			if end <= 0 {
				end = len(data) // no place to cut, a longer tail could exceed the 64KB token limit of bufio.Scanner
			}
			p.Submit(chunk{data: data[:end]})
			tail = data[end:]
		}
		if len(tail) > 0 {
			p.Submit(chunk{data: tail})
		}
		return nil
	})
	if err != nil {
		log.Printf("error walking files: %v", err)
	}

	// close pool and collector, initiate all data sent and no more data expected.
	// not limited by the timeout, as a worker submitting to a closed collector panics
	if err := p.Close(context.WithoutCancel(ctx)); err != nil {
		log.Printf("pool close error: %v", err)
	}
	collector.Close()

	// merge and print results
	totalWords := make(map[string]int)
	var totalBytes int64

	// iterate over collector results, merge words and count bytes
	for worker, err := range collector.Iter() {
		if err != nil {
			log.Printf("result is not complete: %v", err)
			break
		}
		for word, count := range worker.words {
			totalWords[word] += count
		}
		totalBytes += worker.byteCount
	}

	fmt.Printf("\nProcessing statistics: %+v\n", p.Metrics().GetStats())
	fmt.Printf("Total bytes: %d\n", totalBytes)
	fmt.Printf("Unique words: %d\n", len(totalWords))
	fmt.Printf("Short words: %d\n", p.Metrics().Get("short words"))
	fmt.Printf("Long words: %d\n", p.Metrics().Get("long words"))

	// prepare sorted list of words
	type wordCount struct {
		word  string
		count int
	}
	counts := make([]wordCount, 0, len(totalWords))
	for word, count := range totalWords {
		counts = append(counts, wordCount{word, count})
	}

	sort.Slice(counts, func(i, j int) bool {
		return counts[i].count > counts[j].count
	})

	fmt.Printf("\nTop %d words:\n", *topWords)
	for i := 0; i < *topWords && i < len(counts); i++ {
		fmt.Printf("%d. %q: %d times\n", i+1, counts[i].word, counts[i].count)
	}
}
