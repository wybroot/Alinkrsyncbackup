package backup

import (
	"context"
	"strings"
	"time"
)

type bandwidthKey struct{}

// WithBandwidth applies one fixed KiB/s setting to a single queued operation.
func WithBandwidth(ctx context.Context, rate int) context.Context {
	if rate <= 0 {
		return ctx
	}
	return context.WithValue(ctx, bandwidthKey{}, rate)
}

func bandwidth(ctx context.Context) int {
	rate, _ := ctx.Value(bandwidthKey{}).(int)
	return rate
}

// Object drivers transfer complete parts. Charge actual payload bytes at each
// part boundary, including retry reads, without delaying the commit receipt.
type pacedStore struct {
	objects
	ctx  context.Context
	rate int64
}

func pacedObjects(ctx context.Context, o objects) objects {
	rate := bandwidth(ctx)
	if rate == 0 {
		return o
	}
	return pacedStore{o, ctx, int64(rate) * 1024}
}

func (o pacedStore) pace(start time.Time, n int) error {
	delay := time.Duration(int64(n)*int64(time.Second)/o.rate) - time.Since(start)
	if delay <= 0 {
		return o.ctx.Err()
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return o.ctx.Err()
	case <-o.ctx.Done():
		return o.ctx.Err()
	}
}
func (o pacedStore) get(key string, limit int64) ([]byte, error) {
	start := time.Now()
	b, err := o.objects.get(key, limit)
	if err == nil && strings.HasSuffix(key, ".bin") {
		err = o.pace(start, len(b))
	}
	return b, err
}
func (o pacedStore) put(key string, b []byte) error {
	start := time.Now()
	if err := o.objects.put(key, b); err != nil {
		return err
	}
	if strings.HasSuffix(key, ".bin") {
		return o.pace(start, len(b))
	}
	return nil
}
