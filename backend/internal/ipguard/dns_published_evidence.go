package ipguard

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"net/netip"
	"strings"
	"time"
)

type dnsBadIP struct {
	website bool
	ip      string
}
type dnsBadAddresses map[dnsBadIP]bool

// Status "invalid" also covers a local template with no SNI/handshake. That
// must not be treated as proof of an invalid peer certificate for removal.
func dnsVerifiedInvalidPeer(cert *certificateCheck, now time.Time) bool {
	if cert == nil || cert.Status != "invalid" || strings.TrimSpace(cert.ServerName) == "" || cert.Attempts < 1 || cert.Attempts > certificateAttempts || len(cert.Fingerprint) != 64 ||
		cert.CheckedAt.Before(now.Add(-15*time.Minute)) || cert.CheckedAt.After(now) {
		return false
	}
	_, err := hex.DecodeString(cert.Fingerprint)
	return err == nil
}

func dnsExplicitFailures(c dnsConfig, items []dnsCandidate, extra []dnsBadAddresses) dnsBadAddresses {
	result := dnsBadAddresses{}
	for _, set := range extra {
		for key, confirmed := range set {
			if confirmed {
				result[key] = true
			}
		}
	}
	for _, item := range items {
		if item.explicitFailure && item.State == "failed" && (item.Pool != "cf" || (c.WebsiteEnabled && c.WebsiteURL != "" && item.HTTPSURL == c.WebsiteURL && item.HTTPSState == "failed")) {
			result[dnsBadIP{item.Pool == "cf", item.IP}] = true
		}
	}
	return result
}

type dnsPublishedFact struct {
	provider                     string
	blacklisted, invalidNodeCert bool
}

// Use the existing longest enabled network label first, even when it is not
// one of the named hosts. Where that label is absent, follow the available-IP
// projection's holder/name precedence only when the longest announced prefix
// has exactly one origin and it agrees with any explicit network ASN. Counting
// the tied origins (rather than taking an arbitrary one) is important for MOAS.
const dnsProviderJoin = networkInfoJoin + ` LEFT JOIN LATERAL (
 SELECT max(best.label) AS label FROM (
   SELECT ('AS'||a.asn_number) AS asn,COALESCE(NULLIF(a.holder,''),a.name,'') AS label
   FROM asn_prefixes p JOIN asns a ON a.id=p.asn_id
   WHERE COALESCE(info.provider,'')='' AND p.prefix >>= s.ip
   ORDER BY masklen(p.prefix) DESC FETCH FIRST 1 ROW WITH TIES
 ) best HAVING count(*)=1 AND (COALESCE(info.asn,'')='' OR upper(trim(info.asn))=max(best.asn))
) dnsasn ON true `

const dnsProviderColumn = `COALESCE(NULLIF(info.provider,''),dnsasn.label,'')`

func dnsManagedPublishedA(c dnsConfig, r dnsRemoteRecord) bool {
	prefix, ok := strings.CutSuffix(r.Name, "."+c.Domain)
	return ok && r.Type == "A" && (dnsCountry(prefix) != "" || (c.WebsiteEnabled && prefix == "url")) &&
		(r.Line == "default_view" || (dnsProviderName(c.Provider) == "huawei" && (r.Line == "Dianxin" || r.Line == "Liantong")))
}

// A single bounded lookup of the actually published IPv4 values. A provider
// read is needed for a website address retained outside the current snapshot;
// explicit safety evidence is needed even when a bad address is no longer a
// candidate. Missing evidence is NOT a failure. Node TLS is not website TLS.
func (a *app) dnsPublishedFacts(ctx context.Context, c dnsConfig, records []dnsRemoteRecord) (map[string]dnsPublishedFact, error) {
	out := map[string]dnsPublishedFact{}
	ips := []string{}
	for _, r := range records {
		if !dnsManagedPublishedA(c, r) {
			continue
		}
		for _, ip := range r.Values {
			addr, err := netip.ParseAddr(ip)
			if err != nil || !addr.Is4() || !publicMetadataPrefix(netip.PrefixFrom(addr, 32)) {
				continue
			}
			if _, exists := out[ip]; !exists {
				ips = append(ips, ip)
				out[ip] = dnsPublishedFact{}
			}
		}
	}
	if len(ips) == 0 {
		return out, nil
	}
	rows, err := a.db.Query(ctx, `SELECT host(s.ip),`+dnsProviderColumn+`,
 EXISTS(SELECT 1 FROM ip_blacklist b WHERE b.ip=s.ip),
 (SELECT p.certificate FROM node_ip_pool p WHERE p.ip=s.ip AND p.protocol='grpc' AND p.certificate->>'status'='invalid'
 AND p.checked_at>=now()-interval '15 minutes' AND p.checked_at<=now()
 AND EXISTS(SELECT 1 FROM nodes n WHERE n.enabled AND n.share_uri<>'' AND md5(n.share_uri)=p.config_hash)
 AND NOT EXISTS(SELECT 1 FROM node_ip_evidence good WHERE good.ip=s.ip AND good.protocol='grpc' AND good.available)), now()
 FROM unnest($1::inet[]) s(ip) `+dnsProviderJoin, ips)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var f dnsPublishedFact
		var raw []byte
		var now time.Time
		var ip string
		if err := rows.Scan(&ip, &f.provider, &f.blacklisted, &raw, &now); err != nil {
			return nil, err
		}
		// A later connection timeout may advance the pool row's checked_at
		// while deliberately retaining an old certificate. Use its own time;
		// malformed/legacy metadata isn't a removal receipt.
		var cert certificateCheck
		if len(raw) > 0 && json.Unmarshal(raw, &cert) == nil {
			f.invalidNodeCert = dnsVerifiedInvalidPeer(&cert, now)
		}
		out[ip] = f
	}
	return out, rows.Err()
}
