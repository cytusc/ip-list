package ipguard

import (
	"encoding/json"
	"regexp"
	"strings"
)

type usPingLimit struct {
	name          string
	green         float64
	place, region *regexp.Regexp
}

var usPingLimits = func() []usPingLimit {
	var rules []struct {
		Name          string
		Green         float64
		Place, Region string
	}
	if err := json.Unmarshal([]byte(pingUSRegions), &rules); err != nil {
		panic(err)
	}
	limits := make([]usPingLimit, 0, len(rules))
	for _, rule := range rules {
		limits = append(limits, usPingLimit{rule.Name, rule.Green, regexp.MustCompile(rule.Place), regexp.MustCompile(rule.Region)})
	}
	return limits
}()

func ProtocolURLTestLimits(protocol, country, region, city string) (float64, float64) {
	ping, gap := URLTestLimits(country, region, city)
	if protocol == "vmess" && strings.EqualFold(strings.TrimSpace(country), "HK") {
		gap = 200
	}
	return ping, gap
}

func URLTestLimits(country, region, city string) (pingMS, gapMS float64) {
	switch strings.ToUpper(strings.TrimSpace(country)) {
	case "HK", "MO":
		return 50, 40
	case "TW":
		return 60, 40
	case "JP", "KR":
		return 70, 40
	case "SG":
		return 80, 40
	case "MY", "TH", "VN", "PH", "ID", "KH", "LA", "MM", "BN", "TL":
		return 100, 40
	case "GB":
		return 200, 60
	case "US":
		place := strings.ToLower(region + " " + city)
		region = strings.ToLower(strings.TrimSpace(region))
		for _, limit := range usPingLimits {
			if limit.place.MatchString(place) || limit.region.MatchString(region) {
				if limit.name == "美国西部" {
					return limit.green, 130
				}
				return limit.green, 40
			}
		}
		return 160, 40
	default:
		return 200, 40
	}
}
