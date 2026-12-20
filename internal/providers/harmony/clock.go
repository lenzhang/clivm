package harmony

import (
	"context"
	"fmt"

	"clivm/internal/adapters"
)

// Keep the restore barrier in sync with the daemon's admission check.
const maxClockSkewMS = 1000

func measureGuestClockSkew(ctx context.Context, h HDC) (skewMS int64, rttMS int64, precise bool, err error) {
	return adapters.MeasureClockSkew(ctx, func(ctx context.Context, format string) ([]byte, error) {
		return h.Run(ctx, "shell", "date", format)
	})
}

func checkClockSkew(skewMS int64) error {
	if skewMS < -maxClockSkewMS || skewMS > maxClockSkewMS {
		return fmt.Errorf("guest clock skew %d ms exceeds limit of %d ms", skewMS, maxClockSkewMS)
	}
	return nil
}
