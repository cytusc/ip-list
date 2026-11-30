package ipguard

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCloudflareApplyReconcilesMultipleRecords(t *testing.T) {
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/zones":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"result":  []map[string]any{{"id": "zone-1", "name": "9929.kdns.fr", "status": "active"}},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/zones/zone-1/dns_records":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"result": []map[string]any{
					{"id": "id-1", "name": "hk.9929.kdns.fr", "type": "A", "content": "9.9.9.9", "ttl": 300, "proxied": false},
					{"id": "id-2", "name": "hk.9929.kdns.fr", "type": "A", "content": "8.8.8.8", "ttl": 300, "proxied": false},
					{"id": "id-3", "name": "oss.9929.kdns.fr", "type": "A", "content": "3.3.3.3", "ttl": 60, "proxied": true},
				},
			})
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/zones/zone-1/dns_records/"):
			calls = append(calls, "DELETE "+strings.TrimPrefix(r.URL.Path, "/zones/zone-1/dns_records/"))
			_, _ = w.Write([]byte(`{"success":true,"result":{"id":"deleted"}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/zones/zone-1/dns_records":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			calls = append(calls, "POST "+body["content"].(string))
			_, _ = w.Write([]byte(`{"success":true,"result":{"id":"created"}}`))
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			_, _ = w.Write([]byte(`{"success":false,"errors":[{"code":1,"message":"unexpected"}]}`))
		}
	}))
	defer srv.Close()
	t.Setenv("CLOUDFLARE_API_TOKEN", "test-token")
	t.Setenv("CLOUDFLARE_API_BASE", srv.URL)
	provider, err := newCloudflareDNS()
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	zone, err := provider.Zone(ctx, "9929.kdns.fr")
	if err != nil || zone != "zone-1" {
		t.Fatalf("zone=%q err=%v", zone, err)
	}
	err = provider.Apply(ctx, zone, dnsPlanRecord{Name: "hk.9929.kdns.fr", Type: "A", Desired: []string{"1.1.1.1", "9.9.9.9"}, Action: "update"}, 300)
	if err != nil {
		t.Fatal(err)
	}
	if len(calls) != 2 || calls[0] != "DELETE id-2" || calls[1] != "POST 1.1.1.1" {
		t.Fatalf("unexpected writes: %#v", calls)
	}
}
