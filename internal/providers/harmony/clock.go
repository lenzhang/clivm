package harmony

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Keep the restore barrier in sync with the daemon's admission check.
const maxClockSkewMS = 1000

func measureGuestClockSkew(ctx context.Context, h HDC) (skewMS int64, rttMS int64, precise bool, err error) {
	read := func(format string) (string, int64, int64, error) {
		t0 := time.Now()
		out, err := h.Run(ctx, "shell", "date", format)
		t1 := time.Now()
		return strings.TrimSpace(string(out)), t0.UnixMilli(), t1.UnixMilli(), err
	}
	stamp, t0, t1, err := read("+%s%3N")
	ms, parseErr := strconv.ParseUint(stamp, 10, 63)
	if err == nil && parseErr == nil && len(stamp) >= 13 {
		skewMS, rttMS = clockSkew(t0, t1, int64(ms), true)
		return skewMS, rttMS, true, nil
	}
	// Some guests echo the unsupported %3N literally. Time the fallback independently.
	if ctx.Err() != nil {
		return 0, 0, false, ctx.Err()
	}
	stamp, t0, t1, err = read("+%s")
	if err != nil {
		return 0, 0, false, err
	}
	sec, parseErr := strconv.ParseUint(stamp, 10, 63)
	if parseErr != nil || len(stamp) != 10 {
		return 0, 0, false, fmt.Errorf("invalid guest date: %q", stamp)
	}
	skewMS, rttMS = clockSkew(t0, t1, int64(sec)*1000, false)
	return skewMS, rttMS, false, nil
}

// Return only the signed skew outside the possible measurement interval.
// A whole-second reading can represent any millisecond in that second.
func clockSkew(t0, t1, guestMS int64, precise bool) (int64, int64) {
	mid, rtt := (t0+t1)/2, t1-t0
	raw := guestMS - mid
	low, high := raw-rtt/2, raw+rtt/2
	if !precise {
		high += 999
	}
	if low > 0 {
		return low, rtt
	}
	return min(high, 0), rtt
}

func checkClockSkew(skewMS int64) error {
	if skewMS < -maxClockSkewMS || skewMS > maxClockSkewMS {
		return fmt.Errorf("guest clock skew %d ms exceeds limit of %d ms", skewMS, maxClockSkewMS)
	}
	return nil
}
