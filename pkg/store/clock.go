package store

import (
	"context"
	"time"
)

type timeKey struct{}

// WithTime supplies the command's time so each replica applies it identically.
func WithTime(ctx context.Context, t time.Time) context.Context {
	return context.WithValue(ctx, timeKey{}, t.UTC())
}

func now(ctx context.Context) time.Time {
	if t, ok := ctx.Value(timeKey{}).(time.Time); ok {
		return t
	}
	return time.Now().UTC()
}
