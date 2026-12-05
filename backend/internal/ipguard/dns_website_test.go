package ipguard

import (
	"context"
	"errors"
	"math"
	"slices"
	"testing"
)

func TestDNSWebsiteChecksOnlyEligibleUncachedIPs(t *testing.T) {
	c := dnsTestConfig()
	c.WebsiteEnabled, c.WebsiteURL, c.MaxIPs = true, "https://status.icu.im/", 50
	items := []dnsCandidate{
		{IP: "1.1.1.1", Pool: "cf", Country: "HK", State: "healthy", Delay: 20},
		{IP: "1.0.0.1", Pool: "cf", Country: "HK", State: "healthy", Delay: 30},
		{IP: "8.8.8.8", Pool: "cf", Country: "HK", State: "healthy", Delay: 31},
		{IP: "9.9.9.9", Pool: "cf", Country: "JP", State: "healthy", Delay: 100},
		{IP: "8.8.4.4", Pool: "cf", Country: "SG", State: "healthy", Delay: 200},
		{IP: "4.2.2.2", Pool: "cf", Country: "US", State: "healthy", Delay: 10},
		{IP: "4.2.2.1", Country: "HK", State: "healthy", Delay: 10},
	}
	dnsSelectLatency(items)
	results := dnsVerifyWebsite(context.Background(), c.WebsiteURL, items, map[string]bool{"1.1.1.1": true}, func(_ context.Context, ip, target string) (int, error) {
		if target != c.WebsiteURL {
			t.Errorf("unexpected target %s", target)
		}
		if ip == "9.9.9.9" {
			return 503, errors.New("HTTP 503")
		}
		return 200, nil
	})
	if len(results) != 3 {
		t.Fatalf("probed %d IPs, want 3: %+v", len(results), results)
	}
	got := dnsDesired(c, items)["url.reiiv.com/A"].Desired
	want := []string{"1.0.0.1", "1.1.1.1", "8.8.4.4"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

func TestDNSValidateNormalizesWebsiteURL(t *testing.T) {
	c := dnsTestConfig()
	c.WebsiteEnabled = true
	c.WebsiteURL = "https://Sub.Bycn.de"
	if err := c.validate(); err != nil {
		t.Fatal(err)
	}
	if c.WebsiteURL != "https://sub.bycn.de/" {
		t.Fatalf("normalized website URL = %q", c.WebsiteURL)
	}
}

func TestWebsiteDNSUsesSharedLatencySelection(t *testing.T) {
	c := dnsTestConfig()
	c.WebsiteEnabled = true
	c.MaxIPs = 10
	candidates := []dnsCandidate{
		{IP: "1.1.1.1", Country: "HK", Pool: "cf", State: "healthy", Delay: 150},
		{IP: "8.8.8.8", Country: "JP", Pool: "cf", State: "healthy", Delay: 48},
		{IP: "9.9.9.9", Country: "SG", Pool: "cf", State: "healthy", Delay: 48},
		{IP: "8.8.4.4", Country: "US", Pool: "cf", State: "healthy", Delay: 58},
		{IP: "1.0.0.1", Country: "US", Pool: "cf", State: "healthy", Delay: 58.1},
		{IP: "208.67.222.222", Country: "FR", Pool: "cf", State: "healthy", Delay: 68},
		{IP: "208.67.220.220", Country: "HK", Pool: "cf", State: "unknown"},
		{IP: "4.2.2.1", Country: "HK", Pool: "cf", State: "healthy", Delay: math.NaN()},
		{IP: "4.2.2.2", Country: "HK", State: "healthy", Delay: 10},
	}
	dnsSelectLatency(candidates)
	got := dnsDesired(c, candidates)["url.reiiv.com/A"].Desired
	want := []string{"1.1.1.1", "8.8.8.8", "9.9.9.9"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
}
