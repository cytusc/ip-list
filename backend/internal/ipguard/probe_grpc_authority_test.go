package ipguard

import "testing"

func TestVlessGRPCEmptyAuthorityExport(t *testing.T) {
	const base = "vless://abcd0000-0000-4000-8000-abcd00000000@192.0.2.1:443?type=grpc&security=tls&sni=example.org&serviceName=test&mode=gun"
	if _, err := NewURLTestProbe(base+"&authority=", ""); err != nil {
		t.Fatal("sing-box did not accept the empty exported authority")
	}
	if _, err := NewXrayGRPCDiagnostic(base+"&authority=", ""); err != nil {
		t.Fatal("Xray did not accept the empty exported authority")
	}
	for _, extra := range []string{"&authority=other.example", "&authority=&authority="} {
		if _, err := NewURLTestProbe(base+extra, ""); err == nil {
			t.Fatal("unsupported authority override was accepted")
		}
	}
}
