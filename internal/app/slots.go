package app

import (
	"context"
	"errors"
	"fmt"

	"github.com/brymartinez/foreman/internal/task"
)

// ErrNoSlot refuses an automatic start while auto.max_concurrent runs are under way.
var ErrNoSlot = errors.New("waiting for a free slot")

// ReserveSlot holds one automatic start's slot through route and branch resolution.
func (a App) ReserveSlot(ctx context.Context, key task.Key) (StartSlot, error) {
	return a.acquireStart(ctx, key, a.MaxConcurrent)
}

func (a App) acquireStart(ctx context.Context, key task.Key, max int) (StartSlot, error) {
	if a.Slots == nil {
		return nil, errors.New("start reservations are not configured")
	}
	slot, err := a.Slots.Acquire(ctx, key, max)
	if err != nil && !errors.Is(err, ErrNoSlot) {
		return nil, fmt.Errorf("record the start reservation: %w", err)
	}
	return slot, err
}
