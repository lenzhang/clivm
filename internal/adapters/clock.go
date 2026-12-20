package adapters

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// MeasureClockSkew reads the guest's wall clock with date and returns its
// offset from the host in milliseconds, the round trip and whether the
// guest gave milliseconds. date runs one date command in the guest with the
// given format and returns its output.
func MeasureClockSkew(ctx context.Context, date func(ctx context.Context, format string) ([]byte, error)) (skewMS, rttMS int64, precise bool, err error) {
	read := func(format string) (string, int64, int64, error) {
		t0 := time.Now()
		out, err := date(ctx, format)
		t1 := time.Now()
		return strings.TrimSpace(string(out)), t0.UnixMilli(), t1.UnixMilli(), err
	}
	stamp, t0, t1, err := read("+%s%3N")
	ms, parseErr := strconv.ParseUint(stamp, 10, 63)
	if err == nil && parseErr == nil && len(stamp) >= 13 {
		skewMS, rttMS = ClockSkew(t0, t1, int64(ms), true)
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
	skewMS, rttMS = ClockSkew(t0, t1, int64(sec)*1000, false)
	return skewMS, rttMS, false, nil
}

// ClockSkew returns only the signed skew outside the interval a reading
// can fall in. t0 and t1 bracket the command that read guestMS. A
// whole-second reading can represent any millisecond in that second.
func ClockSkew(t0, t1, guestMS int64, precise bool) (skewMS, rttMS int64) {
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
