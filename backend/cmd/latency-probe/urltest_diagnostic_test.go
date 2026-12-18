package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestURLTestDiagnosticRejectsBeforeMeasuring(t *testing.T) {
	const syntheticID = "49f2f964-46d4-4ba6-a5f7-3fd4234a89a1"
	const node = "vless://" + syntheticID + "@192.0.2.1:443?security=tls&type=grpc&sni=example.org&serviceName=diag"
	cases := []struct{ name, core, raw, adapter, want string }{
		{"sing-box rejects multi", "sing-box", node + "&mode=multi&authority=", "", "unsupported_core_transport"},
		{"unknown mode", "xray", node + "&mode=unknown", "", "invalid_node_config"},
		{"duplicate mode", "xray", node + "&mode=gun&mode=multi", "", "invalid_node_config"},
		{"authority override", "xray", node + "&mode=multi&authority=other.example", "", "invalid_node_config"},
		{"invalid adapter", "xray", node + "&mode=multi", "ipguard-no-such-test-adapter", "invalid_interface"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var out bytes.Buffer
			err := runURLTestDiagnostic([]string{"-core", c.core, "-ip", "192.0.2.1", "-interface", c.adapter}, strings.NewReader(c.raw), &out)
			if err != nil {
				t.Fatal(err)
			}
			var got map[string]any
			if err := json.Unmarshal(out.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if got["failure_kind"] != c.want || got["measurement_engine"] != c.core || got["real_latency_ms"] != nil || strings.Contains(out.String(), syntheticID) {
				t.Fatalf("unexpected result: %v", got)
			}
		})
	}
}
