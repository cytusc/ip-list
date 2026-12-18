package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"ipguard/backend/internal/ipguard"
)

func TestReadSubscriptionNodes(t *testing.T) {
	const text = "\ufeff# comment\r\nvmess://one\r\nvless://two\r\n"
	for _, raw := range []string{text, base64.StdEncoding.EncodeToString([]byte(text)), base64.RawURLEncoding.EncodeToString([]byte(text))} {
		n, err := readSubscriptionNodes(strings.NewReader(raw))
		if err != nil || len(n) != 2 || n[0] != "vmess://one" || n[1] != "vless://two" {
			t.Fatalf("unexpected parse: %v", err)
		}
	}
	for _, raw := range []string{"", "<html>login</html>", "https://example.test/token", strings.Repeat("vmess://one\n", 201), strings.Repeat("a", maxSubscriptionBytes+1)} {
		if _, err := readSubscriptionNodes(strings.NewReader(raw)); err == nil {
			t.Fatal("invalid or oversized input accepted")
		}
	}
}

func TestSubscriptionScreenReport(t *testing.T) {
	nodes := []string{"vmess://private-one", "vless://private-two", "hysteria2://private-three"}
	r, err := executeSubscriptionScreen(context.Background(), nodes, 2, func(_ context.Context, raw, target string) ipguard.SubscriptionScreenResult {
		if target != "https://www.gstatic.com/generate_204" {
			t.Error("unexpected target")
		}
		if raw == nodes[1] {
			return ipguard.SubscriptionScreenResult{Protocol: "vless-grpc", FailureKind: "timeout"}
		}
		return ipguard.SubscriptionScreenResult{Protocol: "example", ProxyLatency: ipguard.ProxyLatency{BestMS: 42, FirstMS: 58, ReusedMS: 42}}
	})
	b, _ := json.Marshal(r)
	if err != nil || r.Engine != "xray" || r.Total != 3 || r.Succeeded != 2 || r.Results[1].Index != 2 || r.Results[1].FailureKind != "timeout" || strings.Contains(string(b), "private") {
		t.Fatal("unexpected or unsafe report")
	}
	var out bytes.Buffer
	if err := runSubscriptionScreen(context.Background(), []string{"-unknown=private"}, strings.NewReader(""), &out); err == nil || strings.Contains(err.Error(), "private") {
		t.Fatal("unredacted command error")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = executeSubscriptionScreen(ctx, nodes, 2, func(context.Context, string, string) ipguard.SubscriptionScreenResult {
		t.Error("started an attempt after cancellation")
		return ipguard.SubscriptionScreenResult{}
	})
	if err != context.Canceled {
		t.Fatal("cancellation not returned")
	}
}
