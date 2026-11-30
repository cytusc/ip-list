package ipguard

import (
	"fmt"
	"strings"
)

// The worker runs one DNS policy at a time. Older rows have no provider field
// and must keep using Huawei Cloud until the init migration updates them.
func dnsProviderName(provider string) string {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "", "huawei":
		return "huawei"
	case "cloudflare":
		return "cloudflare"
	default:
		return strings.ToLower(strings.TrimSpace(provider))
	}
}

func dnsProviderLabel(provider string) string {
	if dnsProviderName(provider) == "cloudflare" {
		return "Cloudflare DNS"
	}
	return "华为云 DNS"
}

func dnsCredentialsReady(provider string) bool {
	switch dnsProviderName(provider) {
	case "cloudflare":
		return cloudflareCredentialsReady()
	default:
		return huaweiCredentialsReady()
	}
}

func newDNSProvider(provider string) (dnsProvider, error) {
	switch dnsProviderName(provider) {
	case "cloudflare":
		return newCloudflareDNS()
	case "huawei":
		return newHuaweiDNS()
	default:
		return nil, fmt.Errorf("不支持的 DNS 服务商 %q", provider)
	}
}
