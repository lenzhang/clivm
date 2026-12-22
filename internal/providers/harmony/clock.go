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

// skewLimitMS resolves Config.MaxClockSkewMS: zero or less keeps the shared
// default limit.
func skewLimitMS(limitMS int64) int64 {
	if limitMS <= 0 {
		return maxClockSkewMS
	}
	return limitMS
}

// checkDevEcoClockSkew applies the configurable DevEco limit. The guest
// clock cannot be set here, so the failure only reports the measured skew
// and names the setting.
func checkDevEcoClockSkew(skewMS, limitMS int64) error {
	limitMS = skewLimitMS(limitMS)
	if skewMS < -limitMS || skewMS > limitMS {
		return fmt.Errorf("guest clock skew %d ms exceeds the limit of %d ms (CLIVM_HARMONY_MAX_CLOCK_SKEW_MS raises it); time-sensitive checks are not valid above %d ms", skewMS, limitMS, maxClockSkewMS)
	}
	return nil
}
