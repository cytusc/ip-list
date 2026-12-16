package ipguard

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func TestHomeCandidateCIDRs(t *testing.T) {
	want := []string{"1.1.1.0/24", "8.8.8.8/32"}
	if got := homeCandidateCIDRs("1.1.1.0/24, 8.8.8.8/32"); !reflect.DeepEqual(got, want) {
		t.Fatal(got)
	}
	for _, invalid := range []string{"", "1.0.0.0/8", "1.1.1.1/24", "::1/128", strings.Repeat("1.1.1.1/32 ", 65)} {
		if got := homeCandidateCIDRs(invalid); got != nil {
			t.Fatalf("accepted %q", invalid)
		}
	}
}

func TestHomeSelectorCandidates(t *testing.T) {
	app := paginationApp(t)
	t.Setenv("CONTROL_INTERNAL_TOKEN", "test-only")
	t.Setenv("HOME_SELECTOR_CIDRS", "")
	if _, err := app.db.Exec(context.Background(), `
 INSERT INTO available_ip_snapshot(ip,country,last_checked_at) VALUES
 ('1.1.1.1','JP',now()-interval '1 minute'),('1.1.1.2','JP',now()),('1.1.1.3','JP',now()-interval '2 minutes'),
 ('1.1.1.4','JP',now()+interval '1 minute'),('1.1.1.5','JP',now()-interval '25 hours'),('1.1.1.6','CN',now()),
 ('1.1.1.7','SG',now()),('1.1.1.8','SG',now()),('8.8.8.8','JP',now()),('10.0.0.1','HK',now());
 INSERT INTO ip_blacklist(ip) VALUES('1.1.1.4');
 INSERT INTO ip_location_overrides(ip,country) VALUES('1.1.1.7','GB')`); err != nil {
		t.Fatal(err)
	}
	handler := app.InternalHandler()
	call := func(token string, status int) string {
		t.Helper()
		req := httptest.NewRequest("GET", "/home-selector/candidates", nil)
		req.Header.Set("X-Internal-Auth", token)
		req.Header.Set("X-Internal-User-ID", "home-selector-reader")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != status {
			t.Fatalf("want status %d, got %d: %s", status, w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	call("test-only", 503)
	t.Setenv("HOME_SELECTOR_CIDRS", "1.1.1.0/24 10.0.0.0/24")
	call("", 401)
	var result struct {
		Countries map[string][]string
	}
	data := call("test-only", 200)
	want := map[string][]string{"JP": {"1.1.1.2", "1.1.1.1"}, "SG": {"1.1.1.8"}}
	if err := json.Unmarshal([]byte(data), &result); err != nil || !reflect.DeepEqual(result.Countries, want) {
		t.Fatal(data, err)
	}
}
