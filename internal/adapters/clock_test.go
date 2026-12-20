package adapters

import "testing"

func TestClockSkew(t *testing.T) {
	const sec = 1700000000000
	for _, tc := range []struct {
		start, end, guest int64
		precise           bool
		want              int64
	}{
		{100, 140, 190, true, 50},
		{100, 140, 30, true, -70},
		{100, 140, 125, true, 0},
		{100, 141, 141, true, 1},
		{950, 950, 0, false, 0},
		{990, 1030, 0, false, 0},
		{1050, 1090, 0, false, -51},
		{950, 980, 1000, false, 20},
	} {
		skew, rtt := ClockSkew(sec+tc.start, sec+tc.end, sec+tc.guest, tc.precise)
		if skew != tc.want || rtt != tc.end-tc.start {
			t.Errorf("%+v: skew %d ms, RTT %d ms", tc, skew, rtt)
		}
	}
}
