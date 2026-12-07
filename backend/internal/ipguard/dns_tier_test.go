package ipguard

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func mockDNSTiers(t *testing.T, selectT1 func([]string) []string) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/internal/dns-t1" || r.Header.Get("X-Internal-Auth") != "test-token" {
			http.Error(w, "unexpected request", http.StatusUnauthorized)
			return
		}
		var ips []string
		if err := json.NewDecoder(r.Body).Decode(&ips); err != nil {
			http.Error(w, "invalid payload", http.StatusBadRequest)
			return
		}
		if selectT1 != nil {
			ips = selectT1(ips)
		}
		_ = json.NewEncoder(w).Encode(ips)
	}))
	t.Cleanup(server.Close)
	t.Setenv("CONTROL_ADDR", strings.TrimPrefix(server.URL, "http://"))
	t.Setenv("CONTROL_INTERNAL_TOKEN", "test-token")
}

func TestDNSAdmitsOnlyT1AndLeavesWebsiteIndependent(t *testing.T) {
	mockDNSTiers(t, func(_ []string) []string { return []string{"1.1.1.1"} })
	items := []dnsCandidate{
		{IP: "1.1.1.1", Country: "HK", State: "healthy", Delay: 30},
		{IP: "8.8.8.8", Country: "HK", State: "healthy", Delay: 1},
		{IP: "9.9.9.9", Country: "HK", State: "healthy", Pool: "cf", HTTPSState: "healthy", HTTPSURL: "https://status.icu.im/"},
	}
	if err := dnsAdmitT1(context.Background(), items); err != nil {
		t.Fatal(err)
	}
	c := dnsTestConfig()
	c.WebsiteEnabled, c.WebsiteURL = true, "https://status.icu.im/"
	plan := dnsDesired(c, items)
	if !sameSet(plan["hk."+c.Domain+"/A"].Desired, []string{"1.1.1.1"}) || !sameSet(plan["url."+c.Domain+"/A"].Desired, []string{"9.9.9.9"}) {
		t.Fatalf("unexpected plan: %+v", plan)
	}
	t.Setenv("CONTROL_INTERNAL_TOKEN", "wrong-token")
	if err := dnsAdmitT1(context.Background(), items); err == nil || items[0].State != "pending" || items[2].State != "healthy" {
		t.Fatalf("T1 outage did not fail closed for country DNS only: %+v, %v", items, err)
	}
}
