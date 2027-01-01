package testutil

import (
	"context"

	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// MustLivemode returns the mode on ctx, for test fakes that record it. It
// panics when ctx has none, so a missing postgres.WithLivemode fails the test.
func MustLivemode(ctx context.Context) bool {
	livemode, err := postgres.Livemode(ctx)
	if err != nil {
		panic(err)
	}
	return livemode
}
