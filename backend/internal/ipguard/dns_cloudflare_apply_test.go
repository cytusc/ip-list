package ipguard

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
)

const cfFixtureName = "hk.example.test"
const cfFixturePath = "/zones/zone-1/dns_records"

func cfRR(id, value string) cloudflareDNSRecord {
	return cloudflareDNSRecord{ID: id, Name: cfFixtureName, Type: "A", Content: value, TTL: 300, ModifiedOn: "v1"}
}
func cfUpdate(current, desired []string) dnsPlanRecord {
	return dnsPlanRecord{Name: cfFixtureName, Type: "A", Action: "update", Current: current, Desired: desired}
}

// Every network call in these tests terminates at httptest's loopback listener.
type cfFixture struct {
	sync.Mutex
	provider              *cloudflareDNS
	rows                  map[string]cloudflareDNSRecord
	events                []string
	reads, posts, removes int
	allowPlanList         bool
	hook                  func(*cfFixture, http.ResponseWriter, *http.Request, map[string]any) bool
}

func cfReply(w http.ResponseWriter, result any) {
	_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "result": result})
}
func cfFail(w http.ResponseWriter) {
	w.WriteHeader(429)
	_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "errors": []any{map[string]any{"code": 429, "message": "fixture failure"}}})
}
func cfMock(t *testing.T, records ...cloudflareDNSRecord) *cfFixture {
	t.Helper()
	f := &cfFixture{rows: map[string]cloudflareDNSRecord{}}
	for _, rec := range records {
		f.rows[rec.ID] = rec
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.Lock()
		defer f.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/zones" && r.Method == "GET" {
			cfReply(w, []cloudflareZone{{ID: "zone-1", Name: "example.test", Status: "active"}})
			return
		}
		if r.URL.Path != cfFixturePath && !strings.HasPrefix(r.URL.Path, cfFixturePath+"/") {
			t.Errorf("unexpected DNS scope")
			cfFail(w)
			return
		}
		data := map[string]any{}
		if r.Method == "POST" || r.Method == "PATCH" {
			if err := json.NewDecoder(r.Body).Decode(&data); err != nil {
				t.Error(err)
				cfFail(w)
				return
			}
		}
		id := strings.TrimPrefix(r.URL.Path, cfFixturePath+"/")
		switch r.Method {
		case "GET":
			f.reads++
			f.events = append(f.events, "GET")
		case "POST":
			f.posts++
			f.events = append(f.events, "POST "+fmt.Sprint(data["content"]))
		case "PATCH":
			f.events = append(f.events, "PATCH "+id)
		case "DELETE":
			f.removes++
			f.events = append(f.events, "DELETE "+id)
		default:
			t.Errorf("unexpected DNS method: %s", r.Method)
			cfFail(w)
			return
		}
		if f.hook != nil && f.hook(f, w, r, data) {
			return
		}
		switch r.Method {
		case "GET":
			// Return even unrelated rows: the provider must filter defensively by name/type.
			scoped := r.URL.Query().Get("name")
			if (scoped != cfFixtureName && !(f.allowPlanList && scoped == "")) || r.URL.Query().Get("type") != "" {
				t.Errorf("readback missing exact name or hiding conflicts")
			}
			result := []cloudflareDNSRecord{}
			for _, v := range f.rows {
				result = append(result, v)
			}
			sort.Slice(result, func(i, j int) bool { return result[i].ID < result[j].ID })
			cfReply(w, result)
		case "POST":
			if data["proxied"] != false || data["ttl"] != float64(300) {
				t.Errorf("unexpected flags")
			}
			id := "new-" + strconv.Itoa(f.posts)
			next := cloudflareDNSRecord{ID: id, Name: data["name"].(string), Type: data["type"].(string), Content: data["content"].(string), TTL: int32(data["ttl"].(float64)), ModifiedOn: "v1"}
			f.rows[id] = next
			cfReply(w, next)
		case "PATCH":
			rec, ok := f.rows[id]
			if !ok || len(data) != 2 || data["proxied"] != false || data["ttl"] != float64(300) {
				t.Errorf("PATCH must only set controlled flags")
				cfFail(w)
				return
			}
			rec.TTL, rec.Proxied, rec.ModifiedOn = 300, false, "v2"
			f.rows[id] = rec
			cfReply(w, rec)
		case "DELETE":
			if _, ok := f.rows[id]; !ok {
				t.Errorf("removed absent ID")
			}
			delete(f.rows, id)
			cfReply(w, map[string]string{"id": id})
		}
	}))
	t.Cleanup(srv.Close)
	f.provider = &cloudflareDNS{base: srv.URL, client: srv.Client(), token: "local-fixture"}
	return f
}
func (f *cfFixture) apply(p dnsPlanRecord) error {
	return f.provider.Apply(context.Background(), "zone-1", p, 300)
}
func (f *cfFixture) state() (map[string]cloudflareDNSRecord, []string) {
	f.Lock()
	defer f.Unlock()
	m := map[string]cloudflareDNSRecord{}
	for k, v := range f.rows {
		m[k] = v
	}
	return m, append([]string(nil), f.events...)
}
func (f *cfFixture) inject(h func(*cfFixture, http.ResponseWriter, *http.Request, map[string]any) bool) {
	f.Lock()
	defer f.Unlock()
	f.hook = h
}
func noCFDelete(t *testing.T, f *cfFixture) {
	t.Helper()
	_, events := f.state()
	for _, c := range events {
		if strings.HasPrefix(c, "DELETE ") {
			t.Fatalf("unsafe cleanup: %v", events)
		}
	}
}

func TestCloudflareApplyReconcilesMultipleRecords(t *testing.T) {
	old := cfRR("old", "192.0.2.1")
	keep := cfRR("keep", "192.0.2.2")
	keep.TTL, keep.Proxied = 60, true
	other := cfRR("other", "192.0.2.1")
	other.Name = "other.example.test"
	otherType := cfRR("aaaa", "2001:db8::1")
	otherType.Type = "AAAA"
	f := cfMock(t, old, keep, other, otherType)
	if zone, err := f.provider.Zone(context.Background(), "example.test"); err != nil || zone != "zone-1" {
		t.Fatal("local zone selection failed")
	}
	plan := cfUpdate([]string{"192.0.2.2", "192.0.2.1"}, []string{"192.0.2.3", "192.0.2.2", "192.0.2.3"})
	if err := f.apply(plan); err != nil {
		t.Fatal(err)
	}
	rows, events := f.state()
	if !reflect.DeepEqual(events, []string{"GET", "POST 192.0.2.3", "GET", "PATCH keep", "GET", "DELETE old", "GET"}) {
		t.Fatal(events)
	}
	if len(rows) != 4 || rows["other"] != other || rows["aaaa"] != otherType || rows["keep"].TTL != 300 || rows["keep"].Proxied || rows["new-1"].Content != "192.0.2.3" {
		t.Fatal("unexpected final scope")
	}
}

func TestCloudflareAddOrReadbackFailurePreservesOldAnswers(t *testing.T) {
	for _, fault := range []string{"quota on second add", "lost add acknowledgement", "list timeout", "new value in another name", "new value in another type", "not visible", "wrong TTL", "proxied", "different record ID", "concurrent new record", "changed stale record", "CNAME conflict", "NS conflict", "short list"} {
		t.Run(fault, func(t *testing.T) {
			orig := cfRR("old", "192.0.2.1")
			f := cfMock(t, orig)
			f.inject(func(f *cfFixture, w http.ResponseWriter, r *http.Request, data map[string]any) bool {
				if r.Method == "POST" {
					if fault == "quota on second add" && f.posts == 2 {
						cfFail(w)
						return true
					}
					if fault == "lost add acknowledgement" {
						rec := cfRR("new-1", data["content"].(string))
						f.rows[rec.ID] = rec
						w.WriteHeader(http.StatusBadGateway)
						return true
					}
				}
				if r.Method != "GET" || f.reads != 2 {
					return false
				}
				if fault == "list timeout" {
					cfFail(w)
					return true
				}
				rec := f.rows["new-1"]
				switch fault {
				case "new value in another name":
					rec.Name = "other.example.test"
				case "new value in another type":
					rec.Type = "AAAA"
					rec.Content = "2001:db8::4"
				case "not visible":
					delete(f.rows, "new-1")
					return false
				case "wrong TTL":
					rec.TTL = 60
				case "proxied":
					rec.Proxied = true
				case "different record ID":
					delete(f.rows, "new-1")
					rec.ID = "manual-id"
				case "concurrent new record":
					f.rows["manual"] = cfRR("manual", "192.0.2.9")
				case "changed stale record":
					changed := orig
					changed.ModifiedOn = "edited"
					f.rows["old"] = changed
				case "CNAME conflict", "NS conflict":
					clash := cfRR("manual", "target.example.test")
					clash.Type = strings.Fields(fault)[0]
					f.rows["manual"] = clash
				case "short list":
					_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "result": []cloudflareDNSRecord{orig}, "result_info": map[string]int{"page": 1, "total_pages": 1, "total_count": 3}})
					return true
				}
				f.rows[rec.ID] = rec
				return false
			})
			p := cfUpdate([]string{"192.0.2.1"}, []string{"192.0.2.2", "192.0.2.3"})
			if f.apply(p) == nil {
				t.Fatal("unconfirmed state accepted")
			}
			rows, _ := f.state()
			if rows["old"].ID != "old" {
				t.Fatal("old answer was cleared")
			}
			noCFDelete(t, f)
		})
	}
}

func TestCloudflareRefusesEmptyConflictsAndStalePlansWithoutWrites(t *testing.T) {
	for _, mode := range []string{"delete", "empty", "current changed", "CNAME conflict", "no AAAA masquerade", "non-default line"} {
		t.Run(mode, func(t *testing.T) {
			rr := cfRR("old", "192.0.2.1")
			p := cfUpdate([]string{rr.Content}, []string{"192.0.2.2"})
			switch mode {
			case "delete":
				p.Action = "delete"
			case "empty":
				p.Desired = nil
			case "current changed":
				p.Current = nil
			case "CNAME conflict":
				rr.Type = "CNAME"
			case "no AAAA masquerade":
				p.Desired = []string{"2001:db8::3"}
			case "non-default line":
				p.Line = "Dianxin"
			}
			f := cfMock(t, rr)
			if f.apply(p) == nil {
				t.Fatal("unsafe plan accepted")
			}
			rows, events := f.state()
			if rows["old"] != rr || len(events) > 1 || (len(events) == 1 && events[0] != "GET") {
				t.Fatal(events)
			}
		})
	}
}

func TestCloudflareFencesRemainingDeletesOnMidCleanupDrift(t *testing.T) {
	f := cfMock(t, cfRR("a", "192.0.2.1"), cfRR("b", "192.0.2.2"))
	f.inject(func(f *cfFixture, _ http.ResponseWriter, r *http.Request, _ map[string]any) bool {
		if r.Method == "GET" && f.reads == 3 {
			delete(f.rows, "new-1")
			f.rows["manual"] = cfRR("manual", "192.0.2.4")
		}
		return false
	})
	p := cfUpdate([]string{"192.0.2.1", "192.0.2.2"}, []string{"192.0.2.3"})
	if f.apply(p) == nil {
		t.Fatal("missing replacement between deletions ignored")
	}
	rows, events := f.state()
	if rows["b"].ID != "b" || rows["manual"].ID != "manual" || !reflect.DeepEqual(events, []string{"GET", "POST 192.0.2.3", "GET", "DELETE a", "GET"}) {
		t.Fatal(events)
	}
}

func TestCloudflarePartialAddNeedsFreshPlanThenDoesNotDuplicate(t *testing.T) {
	f := cfMock(t, cfRR("old", "192.0.2.1"))
	f.inject(func(f *cfFixture, w http.ResponseWriter, r *http.Request, _ map[string]any) bool {
		if r.Method == "POST" && f.posts == 2 {
			cfFail(w)
			return true
		}
		return false
	})
	p := cfUpdate([]string{"192.0.2.1"}, []string{"192.0.2.2", "192.0.2.3"})
	if f.apply(p) == nil {
		t.Fatal("quota failure not surfaced")
	}
	noCFDelete(t, f)
	f.inject(nil)
	if f.apply(p) == nil {
		t.Fatal("blind replay of a stale plan accepted")
	}
	noCFDelete(t, f)
	p.Current = append(p.Current, "192.0.2.2")
	if err := f.apply(p); err != nil {
		t.Fatal(err)
	}
	rows, events := f.state()
	if len(rows) != 2 || strings.Count(strings.Join(events, "/"), "POST 192.0.2.2") != 1 {
		t.Fatal("duplicate after review", events)
	}
}

func TestCloudflareCanonicalAAAAAndDuplicateKeeper(t *testing.T) {
	first := cfRR("a", "2001:0db8::1")
	first.Type = "AAAA"
	first.TTL = 60
	second := first
	second.ID = "b"
	second.TTL = 300
	f := cfMock(t, first, second)
	p := cfUpdate([]string{"2001:db8::1", "2001:db8::1"}, []string{"2001:0db8:0:0:0:0:0:1"})
	p.Type = "AAAA"
	if err := f.apply(p); err != nil {
		t.Fatal(err)
	}
	rows, events := f.state()
	if len(rows) != 1 || rows["b"].ID != "b" || !reflect.DeepEqual(events, []string{"GET", "GET", "DELETE a", "GET"}) {
		t.Fatal(events)
	}
}

func TestCloudflareUnknownOutcomeIsFencedByWorker(t *testing.T) {
	for _, fault := range []string{"add response lost", "delete response lost", "delete acknowledged but stale on final read"} {
		t.Run(fault, func(t *testing.T) {
			old := cfRR("old", "192.0.2.1")
			f := cfMock(t, old)
			f.Lock()
			f.allowPlanList = true
			f.Unlock()
			f.inject(func(f *cfFixture, w http.ResponseWriter, r *http.Request, data map[string]any) bool {
				switch {
				case fault == "add response lost" && r.Method == "POST":
					f.rows["new-1"] = cfRR("new-1", data["content"].(string))
					w.WriteHeader(http.StatusBadGateway)
					return true
				case fault == "delete response lost" && r.Method == "DELETE":
					delete(f.rows, "old")
					w.WriteHeader(http.StatusBadGateway)
					return true
				case fault == "delete acknowledged but stale on final read" && r.Method == "DELETE":
					cfReply(w, map[string]string{"id": "old"})
					return true
				}
				return false
			})
			report := dnsReport{Records: []dnsPlanRecord{cfUpdate([]string{old.Content}, []string{"192.0.2.2"})}}
			conf := dnsTestConfig()
			conf.TTL = 300
			remote := cloudflareRemoteRecords([]cloudflareDNSRecord{old})
			if err := applyDNSPlan(context.Background(), conf, &report, f.provider, "zone-1", remote, nil, nil); err == nil || !report.ReconciliationRequired || report.Records[0].Applied {
				t.Fatal("unconfirmed provider operation was reported successful or allowed blind retry")
			}
			rows, events := f.state()
			if strings.Count(strings.Join(events, "/"), "POST ") != 1 || rows["new-1"].Content != "192.0.2.2" {
				t.Fatal("worker repeated or lost the confirmed replacement")
			}
			if fault == "add response lost" {
				noCFDelete(t, f)
			}
			if fault == "delete acknowledged but stale on final read" && rows["old"].ID != "old" {
				t.Fatal("invalid final state accepted")
			}
		})
	}
}

func TestCloudflareDoesNotPatchAConcurrentRenamedRecord(t *testing.T) {
	old := cfRR("old", "192.0.2.1")
	keeper := cfRR("keep", "192.0.2.2")
	keeper.Proxied = true
	f := cfMock(t, old, keeper)
	f.inject(func(f *cfFixture, _ http.ResponseWriter, r *http.Request, _ map[string]any) bool {
		if r.Method == "GET" && f.reads == 2 {
			moved := keeper
			moved.Name = "other.example.test"
			f.rows["keep"] = moved
		}
		return false
	})
	if err := f.apply(cfUpdate([]string{old.Content, keeper.Content}, []string{keeper.Content, "192.0.2.3"})); err == nil {
		t.Fatal("should reject scope drift")
	}
	rows, events := f.state()
	if !rows["keep"].Proxied || rows["old"].ID != "old" || !reflect.DeepEqual(events, []string{"GET", "POST 192.0.2.3", "GET"}) {
		t.Fatal(events)
	}
}
