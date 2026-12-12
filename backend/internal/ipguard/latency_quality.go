package ipguard

import (
	"encoding/json"
	"regexp"
	"strings"
)

type usPingLimit struct {
	green         float64
	place, region *regexp.Regexp
}

var usPingLimits = func() []usPingLimit {
	var rules []struct {
		Green         float64
		Place, Region string
	}
	if err := json.Unmarshal([]byte(pingUSRegions), &rules); err != nil {
		panic(err)
	}
	limits := make([]usPingLimit, 0, len(rules))
	for _, rule := range rules {
		limits = append(limits, usPingLimit{rule.Green, regexp.MustCompile(rule.Place), regexp.MustCompile(rule.Region)})
	}
	return limits
}()

func PingGreenLimit(country, region, city string) float64 {
	switch strings.ToUpper(strings.TrimSpace(country)) {
	case "HK", "MO":
		return 50
	case "TW":
		return 60
	case "JP", "KR":
		return 70
	case "SG":
		return 80
	case "MY", "TH", "VN", "PH", "ID", "KH", "LA", "MM", "BN", "TL":
		return 100
	case "US":
		place := strings.ToLower(region + " " + city)
		region = strings.ToLower(strings.TrimSpace(region))
		for _, limit := range usPingLimits {
			if limit.place.MatchString(place) || limit.region.MatchString(region) {
				return limit.green
			}
		}
		return 160
	default:
		return 200
	}
}
