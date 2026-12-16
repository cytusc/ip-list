package ipguard

import (
	"net/http"
	"net/netip"
	"os"
	"strings"
	"time"
)

func homeCandidateCIDRs(value string) []string {
	fields := strings.Fields(strings.ReplaceAll(value, ",", " "))
	if len(fields) == 0 || len(fields) > 64 {
		return nil
	}
	cidrs := make([]string, 0, len(fields))
	for _, field := range fields {
		prefix, err := netip.ParsePrefix(field)
		if err != nil || prefix != prefix.Masked() || !prefix.Addr().Is4() || prefix.Bits() < 16 {
			return nil
		}
		cidrs = append(cidrs, prefix.String())
	}
	return cidrs
}

func (a *app) homeSelectorCandidates(w http.ResponseWriter, r *http.Request) {
	cidrs := homeCandidateCIDRs(os.Getenv("HOME_SELECTOR_CIDRS"))
	if len(cidrs) == 0 {
		apiError(w, http.StatusServiceUnavailable, "未启用家里云额外候选", nil)
		return
	}
	rows, err := a.db.Query(r.Context(), `
 WITH eligible AS (
 SELECT s.country,s.ip,row_number() OVER(PARTITION BY s.country ORDER BY s.last_checked_at DESC,s.ip) AS rank
 FROM available_ip_snapshot s LEFT JOIN ip_location_overrides o ON o.ip=s.ip
 LEFT JOIN dns_ip_locations l ON l.ip=s.ip AND l.policy_version=3
 WHERE s.country IN ('HK','JP','SG','GB','US') AND s.country=COALESCE(o.country,l.country,s.country)
   AND family(s.ip)=4 AND masklen(s.ip)=32 AND s.ip <<= ANY($1::text[]::cidr[])
   AND NOT (s.ip <<= ANY(ARRAY['0.0.0.0/8','10.0.0.0/8','100.64.0.0/10','127.0.0.0/8',
       '169.254.0.0/16','172.16.0.0/12','192.168.0.0/16','198.18.0.0/15','224.0.0.0/3']::inet[]))
   AND s.last_checked_at BETWEEN now()-interval '24 hours' AND now()+interval '2 minutes'
   AND NOT EXISTS(SELECT 1 FROM ip_blacklist b WHERE b.ip=s.ip)
 ) SELECT country,host(ip) FROM eligible WHERE rank<=2 ORDER BY country,rank`, cidrs)
	if err != nil {
		dbError(w, err)
		return
	}
	defer rows.Close()
	candidates := make(map[string][]string)
	for rows.Next() {
		var country, ip string
		if err := rows.Scan(&country, &ip); err != nil {
			dbError(w, err)
			return
		}
		candidates[country] = append(candidates[country], ip)
	}
	if err := rows.Err(); err != nil {
		dbError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	respond(w, http.StatusOK, map[string]any{"generated_at": time.Now().Unix(), "countries": candidates})
}
