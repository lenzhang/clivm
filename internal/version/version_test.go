package version

import "testing"

func TestCompareSemver(t *testing.T) {
	for _, tc := range []struct {
		a, b  string
		order int
		valid bool
	}{
		{"v0.3.0", "v0.4.0", -1, true},
		{"v1.2.3", "v1.2.3", 0, true},
		{"v1.0.10", "v1.0.9", 1, true},
		{"v10.0.0", "v9.99.99", 1, true},
		{"v1.2.3", "dev", 0, false},
		{"v01.2.3", "v1.2.3", 0, false},
		{"v1.2", "v1.2.3", 0, false},
		{"v1.2.3-rc1", "v1.2.3", 0, false},
	} {
		if got, ok := CompareSemver(tc.a, tc.b); got != tc.order || ok != tc.valid {
			t.Errorf("CompareSemver(%q, %q) = %d, %t", tc.a, tc.b, got, ok)
		}
	}
}
