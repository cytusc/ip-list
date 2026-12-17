package ipguard

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/netip"
	"time"
)

// Reuse the existing, home-side peer-restricted private result socket.
func referenceHomePairs(parent context.Context, protocol string, now time.Time) map[string][2]string {
	ctx, cancel := context.WithTimeout(parent, 3*time.Second)
	defer cancel()
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "tcp", "100.64.0.2:28199")
	if err != nil {
		return nil
	}
	defer conn.Close()
	if err = conn.SetReadDeadline(now.Add(3 * time.Second)); err != nil {
		return nil
	}
	var payload struct {
		Candidates struct {
			At    int64                `json:"at"`
			Pairs map[string][2]string `json:"pairs"`
		} `json:"_speed_candidates"`
	}
	if json.NewDecoder(io.LimitReader(conn, 16384)).Decode(&payload) != nil {
		return nil
	}
	age := now.Sub(time.Unix(payload.Candidates.At, 0))
	if age < 0 || age > 90*time.Minute {
		return nil
	}
	output := make(map[string][2]string)
	for _, code := range []string{"HK", "JP", "SG", "GB", "US"} {
		pair := payload.Candidates.Pairs[protocol+"-"+code]
		a, errA := netip.ParseAddr(pair[0])
		b, errB := netip.ParseAddr(pair[1])
		if errA == nil && errB == nil && a != b && validQualityEntry(a) && validQualityEntry(b) {
			output[code] = [2]string{a.String(), b.String()}
		}
	}
	return output
}
