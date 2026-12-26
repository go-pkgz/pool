package pool

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestCollector_Basic(t *testing.T) {
	ctx := context.Background()
	c := NewCollector[string](ctx, 5)

	go func() {
		c.Submit("test1")
		c.Submit("test2")
		c.Submit("test3")
		c.Close()
	}()

	var values []string
	var lastErr error
	for v, err := range c.Iter() {
		if err != nil {
			lastErr = err
			break
		}
		values = append(values, v)
	}

	require.NoError(t, lastErr)
	require.Equal(t, []string{"test1", "test2", "test3"}, values)
}

func TestCollector_WithPool(t *testing.T) {
	for _, tt := range []struct {
		name string
		err  error
		want []int
	}{
		{"all results", nil, []int{1, 2, 3, 4, 5}},
		{"worker fails", errors.New("worker failed"), []int{1, 2, 3}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			collector := NewCollector[int](ctx, 1)
			p := New[int](1, WorkerFunc[int](func(_ context.Context, v int) error {
				if v == 4 && tt.err != nil {
					return tt.err
				}
				collector.Submit(v)
				return nil
			})).WithBatchSize(2)
			require.NoError(t, p.Go(ctx))

			poolErr := make(chan error, 1)
			go func() {
				for i := 1; i <= 5; i++ {
					p.Submit(i)
				}
				poolErr <- p.Close(context.WithoutCancel(ctx))
				collector.Close()
			}()

			var got []int
			for v, err := range collector.Iter() {
				require.NoError(t, err)
				got = append(got, v)
			}
			require.Equal(t, tt.want, got)
			require.ErrorIs(t, <-poolErr, tt.err)
		})
	}
}

func TestCollector_ContextCancellation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond*100)
	defer cancel()

	c := NewCollector[int](ctx, 5)

	go func() {
		c.Submit(1)
		time.Sleep(time.Second) // simulate slow producer
		c.Submit(2)
		c.Close()
	}()

	var values []int
	var lastErr error
	for v, err := range c.Iter() {
		if err != nil {
			lastErr = err
			break
		}
		values = append(values, v)
	}

	require.ErrorIs(t, lastErr, context.DeadlineExceeded)
	require.Equal(t, []int{1}, values)
}

func TestCollector_All(t *testing.T) {
	ctx := context.Background()
	c := NewCollector[int](ctx, 5)

	go func() {
		for i := range 3 {
			c.Submit(i)
		}
		c.Close()
	}()

	values, err := c.All()
	require.NoError(t, err)
	require.Equal(t, []int{0, 1, 2}, values)
}

func TestCollector_All_WithError(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond*100)
	defer cancel()

	c := NewCollector[int](ctx, 5)

	go func() {
		c.Submit(1)
		time.Sleep(time.Second)
		c.Submit(2)
		c.Close()
	}()

	values, err := c.All()
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Equal(t, []int{1}, values)
}

func TestCollector_Multiple(t *testing.T) {
	ctx := context.Background()
	c1 := NewCollector[string](ctx, 5)
	c2 := NewCollector[string](ctx, 5)

	go func() {
		c1.Submit("c1-1")
		c1.Submit("c1-2")
		c1.Close()
	}()

	go func() {
		c2.Submit("c2-1")
		c2.Submit("c2-2")
		c2.Close()
	}()

	v1, err := c1.All()
	require.NoError(t, err)
	require.Equal(t, []string{"c1-1", "c1-2"}, v1)

	v2, err := c2.All()
	require.NoError(t, err)
	require.Equal(t, []string{"c2-1", "c2-2"}, v2)
}

func TestCollector_SubmitAfterCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	c := NewCollector[string](ctx, 1)
	c.Submit("fills the buffer")

	done := make(chan struct{})
	go func() {
		defer close(done)
		c.Submit("waits for room")
	}()
	select {
	case <-done:
		t.Fatal("submitted to a full collector")
	case <-time.After(10 * time.Millisecond):
	}

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Submit still waits after the context is canceled")
	}
}

func TestCollector_CancelIsReportedAfterClose(t *testing.T) {
	for range 50 { // the closed channel and the canceled context are both ready, any of them can win
		ctx, cancel := context.WithCancel(context.Background())
		c := NewCollector[int](ctx, 1)
		p := New[int](1, WorkerFunc[int](func(_ context.Context, v int) error {
			c.Submit(v)
			return nil
		}))
		require.NoError(t, p.Go(ctx))
		cancel()
		p.Submit(1) // lost in the pool, the collector doesn't see it
		require.ErrorIs(t, p.Close(context.Background()), context.Canceled)
		c.Close()

		_, err := c.All()
		require.ErrorIs(t, err, context.Canceled)
	}
}
