package ipguard

import (
	"encoding/json"
	"net/http"
	"os"
)

func (a *app) homeSelectorSpeed(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	mapping := json.RawMessage(os.Getenv("HOME_SELECTOR_SPEED_MAPPING"))
	var groups []json.RawMessage
	if len(mapping) > 8192 || json.Unmarshal(mapping, &groups) != nil || len(groups) > 10 {
		apiError(w, http.StatusServiceUnavailable, "Home speed mapping unavailable", nil)
		return
	}
	var payload []byte
	reference := os.Getenv("HOME_SELECTOR_REFERENCE_PROBE_ID")
	err := a.db.QueryRow(r.Context(), homeSpeedSQL, string(mapping), reference).Scan(&payload)
	if err != nil {
		dbError(w, err)
		return
	}
	respond(w, http.StatusOK, json.RawMessage(payload))
}

const homeSpeedSQL = `WITH mapping AS (
 SELECT m.group_key,m.node_hash,m.probe_id,m.template
 FROM jsonb_to_recordset($1::jsonb)
      AS m(group_key text,node_hash text,probe_id uuid,template text)
 WHERE ($2='' OR m.probe_id::text=$2)
   AND m.group_key ~ '^(vless|vmess)-(HK|JP|SG|GB|US)$'
   AND m.template ~ '^[a-f0-9]{64}$'
), trials AS (
 SELECT DISTINCT ON (m.group_key,m.template,least(t.ip_a,t.ip_b),greatest(t.ip_a,t.ip_b))
   m.group_key,m.template,t.ip_a,t.ip_b,t.completed_at,t.samples
 FROM mapping m
 JOIN preferred_download_trials t ON t.probe_id=m.probe_id AND t.node_hash=m.node_hash
  AND t.protocol=split_part(m.group_key,'-',1) AND t.country=split_part(m.group_key,'-',2)
 JOIN latency_probes p ON p.id=t.probe_id AND p.enabled
 WHERE t.source='cloudflare-4mib-v1' AND NOT t.stopped_for_limit
  AND t.completed_at<=now() AND t.completed_at>now()-interval '6 hours'
  AND t.a_state IN ('passed','below_floor') AND t.b_state IN ('passed','below_floor')
  AND NOT EXISTS(SELECT FROM ip_blacklist b WHERE b.ip IN (t.ip_a,t.ip_b))
 ORDER BY m.group_key,m.template,least(t.ip_a,t.ip_b),greatest(t.ip_a,t.ip_b),t.completed_at DESC
 LIMIT 100
)
SELECT jsonb_build_object('version',1,'carrier',CASE WHEN $2='' THEN 'unicom' ELSE 'external_reference' END,'source','cloudflare-4mib-v1',
 'trials',coalesce(jsonb_agg(jsonb_build_object(
   'group',group_key,'template',template,'at',floor(extract(epoch FROM completed_at))::bigint,
   'pair',jsonb_build_array(host(ip_a),host(ip_b)),'samples',samples)), '[]'::jsonb))
FROM trials`
