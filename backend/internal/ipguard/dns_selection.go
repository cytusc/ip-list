package ipguard

import (
	"sort"
	"strings"
)

// A set, not an ordering exposed by DNS. Keep lower operator limits; never
// fill a short set with a duplicate or with an address that missed admission.
const dnsMaxAnswerIPs = 5

func dnsPreferredRegion(country string) bool {
	switch strings.ToUpper(country) {
	case "HK", "JP", "SG":
		return true
	}
	return false
}

// Exact labels only. The network operator/holder isn't necessarily the
// customer's hosting brand. In particular, never infer one from an address,
// city, ASN number, substring, or a compound/transit provider label.
func dnsHostingRank(provider string) int {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "gomami", "gomami - gomami networks":
		return 0
	case "dmit", "dmit - dmit cloud services":
		return 1
	case "腾讯", "腾讯云", "tencent", "tencent cloud", "tencent-net-ap-cn - tencent building, kejizhongyi avenue":
		return 2
	case "isif", "isif-as isif ou":
		return 3
	case "阿里", "阿里云", "alibaba", "alibaba cloud", "aliyun", "alibaba-cn-net - alibaba (us) technology co., ltd.":
		return 4
	}
	return 5
}

// All entries have already passed the route, health, speed/website and
// (where applicable) regional latency gates. Only membership is selected
// here. Keep the old delay/IP order separately for unrelated countries that
// may borrow HK/JP as a fallback.
func dnsSelectAnswer(items []dnsCandidate, limit int, preferred bool) (selected, latencyOnly []string) {
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].Delay != items[j].Delay {
			return items[i].Delay < items[j].Delay
		}
		return items[i].IP < items[j].IP
	})
	unique := items[:0]
	seen := make(map[string]bool, len(items))
	for _, item := range items {
		if !seen[item.IP] {
			unique = append(unique, item)
			seen[item.IP] = true
		}
	}
	n := min(max(limit, 0), dnsMaxAnswerIPs, len(unique))
	latencyOnly = make([]string, 0, n)
	// For the shared website record, keep exactly the number of slots each
	// region earned by the original cross-region delay/IP comparison. A
	// preferred host in HK must not displace a JP or SG slot.
	slots := map[string]int{}
	for _, item := range unique[:n] {
		latencyOnly = append(latencyOnly, item.IP)
		slots[item.Country]++
	}
	sort.Strings(latencyOnly)
	if !preferred || n == len(unique) {
		return latencyOnly, latencyOnly
	}
	// Stable sort retains the original same-rank delay/IP tie breakers.
	sort.SliceStable(unique, func(i, j int) bool {
		return dnsHostingRank(unique[i].Provider) < dnsHostingRank(unique[j].Provider)
	})
	selected = make([]string, 0, n)
	for _, item := range unique {
		if slots[item.Country] == 0 {
			continue
		}
		selected = append(selected, item.IP)
		slots[item.Country]--
		if len(selected) == n {
			break
		}
	}
	sort.Strings(selected)
	return selected, latencyOnly
}
