package ipguard

import "testing"

func TestDNSSpeedPassed(t *testing.T) {
	for _, tc := range []struct {
		speed float64
		want  bool
	}{
		{4.99, false},
		{5, true},
		{10, true},
	} {
		if got := dnsSpeedPassed(tc.speed); got != tc.want {
			t.Errorf("dnsSpeedPassed(%v) = %v, want %v", tc.speed, got, tc.want)
		}
	}
}
