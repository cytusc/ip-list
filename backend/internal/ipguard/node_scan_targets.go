package ipguard

import (
	"context"
	"iter"
	"net/netip"
)

func (a *app) nodeScanTargets(ctx context.Context, job scanJob, checked []string) (int, iter.Seq[netip.Addr], error) {
	rows, err := a.db.Query(ctx, `SELECT DISTINCT
 CASE WHEN masklen(p.prefix)>masklen(r.cidr::cidr) THEN p.prefix ELSE r.cidr::cidr END::text
 FROM asn_prefixes p JOIN asns a ON a.id=p.asn_id
 CROSS JOIN unnest($1::text[]) AS r(cidr)
 WHERE family(p.prefix)=4 AND p.prefix && r.cidr::cidr
 AND p.country=ANY(a.region_countries)
 AND ($2='' OR a.id::text=$2) AND ($3='' OR p.country=$3)`, job.CIDRs, job.Input.ASNID, job.Input.Country)
	if err != nil {
		return 0, nil, err
	}
	var cidrs []string
	for rows.Next() {
		var cidr string
		if err = rows.Scan(&cidr); err != nil {
			rows.Close()
			return 0, nil, err
		}
		cidrs = append(cidrs, cidr)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return 0, nil, err
	}
	if len(cidrs) == 0 {
		return 0, func(func(netip.Addr) bool) {}, nil
	}
	blocked, err := a.blacklistIPs(ctx, cidrs)
	if err != nil {
		return 0, nil, err
	}
	return scanTargetsExcluding(cidrs, append(checked, blocked...))
}
