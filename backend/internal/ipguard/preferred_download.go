package ipguard

import (
	"context"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const PreferredDownloadBytes = 4 << 20
const preferredDownloadTarget = "https://speed.cloudflare.com/__down?bytes=4194304"
const preferredDownloadSource = "cloudflare-4mib-v1"

type PreferredDownloadTask struct {
	ID        string    `json:"id,omitempty"`
	Interface string    `json:"interface,omitempty"`
	Node      string    `json:"node,omitempty"`
	IPs       [2]string `json:"ips,omitempty"`
}

type PreferredDownloadSample struct {
	Status     int    `json:"status"`
	Bytes      int64  `json:"bytes"`
	DurationMS int64  `json:"duration_ms"`
	Outcome    string `json:"outcome"`
}

type PreferredDownloadReport struct {
	ID      string                    `json:"id"`
	Samples []PreferredDownloadSample `json:"samples"`
}

const (
	downloadPass       = "passed"
	downloadSlow       = "below_floor"
	downloadIncomplete = "incomplete"
	downloadUnknown    = "unconfirmed"
)

func downloadComparisonEnabled() bool { return os.Getenv("PREFERRED_DOWNLOAD_COMPARE") == "1" }

func downloadEvidence(samples []PreferredDownloadSample) string {
	if len(samples) != 2 {
		return downloadUnknown
	}
	slow, incomplete := false, false
	for _, s := range samples {
		switch s.Outcome {
		case "complete":
			if s.Status != http.StatusOK || s.Bytes != PreferredDownloadBytes || s.DurationMS <= 0 {
				return downloadUnknown
			}
			slow = slow || s.DurationMS > 4000
		case "short", "timeout":
			incomplete = true
		default:
			return downloadUnknown
		}
	}
	if incomplete {
		return downloadIncomplete
	}
	if slow {
		return downloadSlow
	}
	return downloadPass
}

func (s PreferredDownloadSample) valid() bool {
	if s.Bytes < 0 || s.Bytes > PreferredDownloadBytes || s.DurationMS < 0 || s.DurationMS > 15000 ||
		s.Status != 0 && (s.Status < 100 || s.Status > 599) {
		return false
	}
	switch s.Outcome {
	case "complete":
		return s.Status == 200 && s.Bytes == PreferredDownloadBytes && s.DurationMS > 0
	case "short":
		return s.Status == 200 && s.Bytes < PreferredDownloadBytes && s.DurationMS > 0
	case "timeout", "transport":
		return s.DurationMS > 0
	case "rate_limited":
		return s.Status == 429 && s.Bytes == 0 && s.DurationMS > 0
	case "target":
		return s.Status != 0 && s.Status != 429 && s.DurationMS > 0
	case "probe", "skipped":
		return s.Status == 0 && s.Bytes == 0 && s.DurationMS == 0
	}
	return false
}

func MeasurePreferredDownload(node string, ips [2]string, iface string) ([]PreferredDownloadSample, error) {
	template, err := preferredProbeTemplate(node, iface)
	if err != nil {
		return nil, err
	}
	addresses := [2]netip.Addr{}
	for i, value := range ips {
		ip, err := netip.ParseAddr(value)
		if err != nil || !validQualityEntry(ip) {
			return nil, errors.New("invalid preferred download entry")
		}
		addresses[i] = ip
	}
	if addresses[0] == addresses[1] {
		return nil, errors.New("duplicate preferred download entry")
	}
	out := make([]PreferredDownloadSample, 0, 4)
	rateLimited := false
	for _, index := range [...]int{0, 1, 1, 0} {
		if rateLimited {
			out = append(out, PreferredDownloadSample{Outcome: "skipped"})
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
		sample := measurePreferredDownload(ctx, template, addresses[index], iface)
		cancel()
		rateLimited = sample.Outcome == "rate_limited"
		out = append(out, sample)
	}
	return out, nil
}

func measurePreferredDownload(ctx context.Context, template map[string]any, ip netip.Addr, iface string) PreferredDownloadSample {
	t, closeProbe, err := singBoxProbeTransport(ctx, template, ip, iface)
	if err != nil {
		return PreferredDownloadSample{Outcome: "probe"}
	}
	defer closeProbe()
	return strictPreferredDownload(ctx, t, preferredDownloadTarget)
}

func strictPreferredDownload(ctx context.Context, transport http.RoundTripper, target string) (sample PreferredDownloadSample) {
	start := time.Now()
	defer func() { sample.DurationMS = max(1, time.Since(start).Milliseconds()) }()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		sample.Outcome = "transport"
		return sample
	}
	request.Header.Set("Cache-Control", "no-cache")
	response, err := transport.RoundTrip(request)
	if err != nil {
		sample.Outcome = "transport"
		if ctx.Err() != nil {
			sample.Outcome = "timeout"
		}
		return sample
	}
	defer response.Body.Close()
	sample.Status = response.StatusCode
	switch {
	case sample.Status == 429:
		sample.Outcome = "rate_limited"
	case sample.Status != 200 || response.ContentLength > PreferredDownloadBytes:
		sample.Outcome = "target"
	default:
		sample.Bytes, err = io.CopyN(io.Discard, response.Body, PreferredDownloadBytes)
		switch {
		case err == nil && response.ContentLength < 0:
			var tail [1]byte
			n, tailErr := io.ReadFull(response.Body, tail[:])
			switch {
			case n == 0 && errors.Is(tailErr, io.EOF):
				sample.Outcome = "complete"
			case ctx.Err() != nil:
				sample.Outcome = "timeout"
			default:
				sample.Outcome = "target"
			}
		case err == nil && response.ContentLength == PreferredDownloadBytes:
			sample.Outcome = "complete"
		case ctx.Err() != nil:
			sample.Outcome = "timeout"
		case errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF):
			sample.Outcome = "short"
		default:
			sample.Outcome = "transport"
		}
	}
	return sample
}

// Only scheduled, authorized current-versus-challenger comparisons enter
// this table; the old probe wire shape and historical speed are left alone.
// An explicitly authorized external collector can measure the home's current
// pair as a reference. Its throughput must not be presented as a home result.
func (a *app) preferredDownloadProbe(w http.ResponseWriter, r *http.Request) (preferredConfig, string, bool) {
	ref := strings.ToLower(strings.TrimSpace(os.Getenv("HOME_SELECTOR_REFERENCE_PROBE_ID")))
	if ref != "" {
		value := r.Header.Get("Authorization")
		scheme, token, hasToken := strings.Cut(value, " ")
		digest, err := hex.DecodeString(os.Getenv("HOME_SELECTOR_REFERENCE_TOKEN_HASH"))
		authenticated := hasToken && strings.EqualFold(scheme, "Bearer") && len(token) >= 32 && len(token) <= 128 &&
			err == nil && subtle.ConstantTimeCompare(probeTokenHash(token), digest) == 1
		if authenticated {
			cfg, enabled := loadPreferredConfig(w, r)
			if cfg.protocol == "" {
				return cfg, "", false
			}
			if !enabled || cfg.unicom == "" || ref == cfg.unicom || ref == cfg.telecom ||
				validate.Var(ref, "uuid") != nil || os.Getenv("HOME_SELECTOR_REFERENCE_INTERFACE") == "" {
				if strings.HasSuffix(r.URL.Path, "/claim") {
					respond(w, 200, PreferredDownloadTask{})
				} else {
					apiError(w, http.StatusForbidden, "Probe is not the reference collector", nil)
				}
				return cfg, "", false
			}
			return cfg, ref, true
		}
	}
	cfg, id := a.urlTestProbe(w, r)
	return cfg, id, false
}

func (a *app) claimPreferredDownload(w http.ResponseWriter, r *http.Request) {
	a.claimPreferredDownloadWithPairs(w, r, referenceHomePairs)
}

func (a *app) claimPreferredDownloadWithPairs(w http.ResponseWriter, r *http.Request,
	readPairs func(context.Context, string, time.Time) map[string][2]string) {
	cfg, id, isReference := a.preferredDownloadProbe(w, r)
	if id == "" {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if cloudSpeedProbe(id) {
		respond(w, 200, PreferredDownloadTask{})
		return
	}
	if !downloadComparisonEnabled() {
		respond(w, 200, PreferredDownloadTask{})
		return
	}
	published := readPublishedNodes(a.publishedNodesPath, cfg.protocol)
	now := time.Now()
	if !isReference && (published == nil || published.VerifiedAt.After(now) || now.Sub(published.VerifiedAt) > 2*time.Hour) {
		respond(w, 200, PreferredDownloadTask{})
		return
	}
	line := "telecom"
	latencyProbe := id
	if isReference {
		latencyProbe, line = cfg.unicom, "unicom"
	}
	if cfg.unicom != "" && id == cfg.unicom {
		// On the default topology the home selector owns the Unicom
		// byte budget. Opt in here only when that lane is not running.
		if os.Getenv("PREFERRED_DOWNLOAD_UNICOM_CENTRAL") != "1" {
			respond(w, 200, PreferredDownloadTask{})
			return
		}
		line = "unicom"
	}
	current := make(map[string]string)
	referencePairs := map[string][2]string{}
	referenceMapping := "[]"
	if isReference {
		referencePairs = readPairs(r.Context(), cfg.protocol, now)
		referenceMapping = os.Getenv("HOME_SELECTOR_SPEED_MAPPING")
		if len(referencePairs) == 0 || len(referenceMapping) > 8192 || !json.Valid([]byte(referenceMapping)) {
			respond(w, 200, PreferredDownloadTask{})
			return
		}
	} else {
		for code, group := range published.Nodes {
			addr, err := netip.ParseAddr(group[line])
			if err == nil && validQualityEntry(addr) {
				current[code] = addr.String()
			}
		}
	}
	var task PreferredDownloadTask
	ctx := r.Context()
	tx, err := a.db.Begin(ctx)
	if err != nil {
		dbError(w, err)
		return
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, "SELECT pg_advisory_xact_lock(736429103)"); err != nil {
		dbError(w, err)
		return
	}
	err = tx.QueryRow(ctx, `WITH templates AS MATERIALIZED (`+cfg.templates+`), eligible AS MATERIALIZED (
 SELECT t.country,t.node_hash,t.share_uri,s.ip,q.paired,`+qualityScoreV2SQL+` AS score
 FROM templates t JOIN available_ip_snapshot s ON s.country=t.country
 JOIN route_quality q ON q.ip=s.ip AND q.node_hash=t.node_hash
 LEFT JOIN ip_location_overrides o ON o.ip=s.ip
 LEFT JOIN dns_ip_locations l ON l.ip=s.ip AND l.policy_version=3
 WHERE q.probe_id=$6 AND q.protocol=$3 AND q.paired>=4 AND `+qualityVerifiedSQL+`
 AND q.measured_at>now()-`+qualityFreshFor+` AND s.country=coalesce(o.country,l.country,s.country)
 AND NOT EXISTS(SELECT FROM ip_blacklist b WHERE b.ip=s.ip)
), normal_choice AS (
 SELECT incumbent.country,incumbent.node_hash,incumbent.share_uri,incumbent.ip AS a,challenger.ip AS b
 FROM eligible incumbent
 JOIN LATERAL (SELECT e.ip FROM eligible e WHERE e.country=incumbent.country AND e.ip<>incumbent.ip
   ORDER BY e.paired DESC,e.score,e.ip LIMIT 1) challenger ON true
 WHERE NOT $8::boolean AND host(incumbent.ip)=($4::jsonb->>incumbent.country)
 AND NOT EXISTS(SELECT FROM preferred_download_trials t WHERE t.probe_id=$2 AND t.protocol=$3
   AND t.country=incumbent.country AND t.budget_day=(now() AT TIME ZONE 'UTC')::date)
 ORDER BY (SELECT max(t.leased_at) FROM preferred_download_trials t
   WHERE t.probe_id=$2 AND t.protocol=$3 AND t.country=incumbent.country) NULLS FIRST,
   incumbent.country LIMIT 1
), reference_choice AS (
 SELECT t.country,t.node_hash,t.share_uri,sa.ip AS a,sb.ip AS b
 FROM templates t JOIN jsonb_each($7::jsonb) pair ON pair.key=t.country
 JOIN available_ip_snapshot sa ON sa.ip=(pair.value->>0)::inet AND sa.country=t.country
 JOIN available_ip_snapshot sb ON sb.ip=(pair.value->>1)::inet AND sb.country=t.country
 WHERE $8::boolean AND sa.ip<>sb.ip
 AND EXISTS(SELECT FROM jsonb_to_recordset($9::jsonb) AS m(group_key text,node_hash text,probe_id uuid)
   WHERE m.group_key=$3||'-'||t.country AND m.node_hash=t.node_hash AND m.probe_id=$2)
 AND NOT EXISTS(SELECT FROM ip_blacklist b WHERE b.ip IN (sa.ip,sb.ip))
 AND NOT EXISTS(SELECT FROM preferred_download_trials d WHERE d.probe_id=$2 AND d.protocol=$3
   AND d.country=t.country AND d.budget_day=(now() AT TIME ZONE 'UTC')::date)
 ORDER BY (SELECT max(d.leased_at) FROM preferred_download_trials d WHERE
   d.probe_id=$2 AND d.protocol=$3 AND d.country=t.country) NULLS FIRST, t.country LIMIT 1
), choice AS (
 SELECT * FROM normal_choice UNION ALL SELECT * FROM reference_choice
), claimed AS (
 INSERT INTO preferred_download_trials(probe_id,protocol,country,node_hash,ip_a,ip_b,source)
 SELECT $2,$3,choice.country,choice.node_hash,choice.a,choice.b,$5 FROM choice
 WHERE (SELECT count(*) FROM preferred_download_trials WHERE probe_id=$2
   AND budget_day=(now() AT TIME ZONE 'UTC')::date)<2
 AND NOT EXISTS(SELECT FROM preferred_download_trials WHERE probe_id=$2 AND protocol=$3
   AND budget_day=(now() AT TIME ZONE 'UTC')::date)
 AND NOT EXISTS(SELECT FROM preferred_download_trials WHERE completed_at IS NULL AND leased_at>now()-interval '3 minutes')
 AND NOT EXISTS(SELECT FROM preferred_download_trials WHERE stopped_for_limit AND leased_at>now()-interval '30 minutes')
 AND NOT EXISTS(SELECT FROM urltest_results WHERE last_quality_attempt ? 'speed_only' AND batch IS NOT NULL AND assigned_at>now()-interval '3 minutes')
 AND NOT EXISTS(SELECT FROM vmess_urltest_results WHERE last_quality_attempt ? 'speed_only' AND batch IS NOT NULL AND assigned_at>now()-interval '3 minutes')
 ON CONFLICT(probe_id,protocol,country,budget_day) DO NOTHING
 RETURNING id,probe_id,country,ip_a,ip_b
) SELECT c.id::text,CASE WHEN $8::boolean THEN $10::text ELSE p.interface_name END,ch.share_uri,host(c.ip_a),host(c.ip_b) FROM claimed c
 JOIN choice ch USING(country) JOIN latency_probes p ON p.id=c.probe_id AND p.enabled`,
		cfg.nodes, id, cfg.protocol, current, preferredDownloadSource, latencyProbe, referencePairs, isReference, referenceMapping, os.Getenv("HOME_SELECTOR_REFERENCE_INTERFACE")).Scan(&task.ID, &task.Interface, &task.Node, &task.IPs[0], &task.IPs[1])
	if errors.Is(err, pgx.ErrNoRows) {
		respond(w, 200, task)
		return
	}
	if err != nil {
		dbError(w, err)
		return
	}
	if err = tx.Commit(ctx); err != nil {
		dbError(w, err)
		return
	}
	respond(w, 200, task)
}

func (a *app) reportPreferredDownload(w http.ResponseWriter, r *http.Request) {
	cfg, id, _ := a.preferredDownloadProbe(w, r)
	if id == "" {
		return
	}
	var report PreferredDownloadReport
	if !decode(w, r, &report) {
		return
	}
	if validate.Var(report.ID, "uuid") != nil || len(report.Samples) != 4 {
		apiError(w, 422, "无效的对照下载报告", nil)
		return
	}
	limited := false
	for _, sample := range report.Samples {
		if !sample.valid() || (sample.Outcome == "skipped") != limited {
			apiError(w, 422, "无效的对照下载样本", nil)
			return
		}
		limited = limited || sample.Outcome == "rate_limited"
	}
	samples, _ := json.Marshal(report.Samples)
	aState := downloadEvidence([]PreferredDownloadSample{report.Samples[0], report.Samples[3]})
	bState := downloadEvidence(report.Samples[1:3])
	var accepted bool
	err := a.db.QueryRow(r.Context(), `WITH templates AS MATERIALIZED (`+cfg.templates+`),
 saved AS (
 UPDATE preferred_download_trials d SET completed_at=now(),samples=$6,a_state=$7,b_state=$8,stopped_for_limit=$9
 FROM templates t WHERE d.id=$2 AND d.probe_id=$3 AND d.protocol=$4 AND d.source=$5
 AND d.completed_at IS NULL AND d.leased_at>now()-interval '3 minutes'
 AND (d.country,d.node_hash)=(t.country,t.node_hash)
 AND NOT EXISTS(SELECT FROM ip_blacklist b WHERE b.ip IN (d.ip_a,d.ip_b))
 AND (SELECT count(*) FROM available_ip_snapshot s WHERE s.ip IN (d.ip_a,d.ip_b) AND s.country=d.country)=2
 RETURNING d.id)
 SELECT EXISTS(SELECT FROM saved) OR EXISTS(
 SELECT FROM preferred_download_trials d WHERE d.id=$2 AND d.probe_id=$3 AND d.protocol=$4 AND d.source=$5
 AND d.completed_at IS NOT NULL AND d.samples=$6)`, cfg.nodes, report.ID, id, cfg.protocol, preferredDownloadSource,
		samples, aState, bState, limited).Scan(&accepted)
	if err != nil {
		dbError(w, err)
		return
	}
	if !accepted {
		apiError(w, 409, "对照下载批次已过期、目标不匹配或结果不同", nil)
		return
	}
	respond(w, 200, map[string]bool{"accepted": true})
}
