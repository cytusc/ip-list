package main

import (
	"net/http"
	"testing"

	"ipguard/backend/internal/websiteprobe"
)

func TestWebsiteRetryPreservesForbidden(t *testing.T) {
	ok := websiteprobe.Result{Success: true, HTTPStatus: http.StatusOK}
	forbidden := websiteprobe.Result{HTTPStatus: http.StatusForbidden, ErrorKind: "http"}
	for _, tc := range []struct {
		name  string
		first websiteprobe.Result
		want  websiteprobe.Result
		calls int
	}{
		{"403 followed by 200", forbidden, forbidden, 1},
		{"timeout followed by 200", websiteprobe.Result{ErrorKind: "timeout"}, ok, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			got := checkWebsiteWithRetry(func() websiteprobe.Result {
				calls++
				if calls == 1 {
					return tc.first
				}
				return ok
			})
			if got != tc.want || calls != tc.calls {
				t.Fatalf("reported %+v after %d requests, want %+v after %d", got, calls, tc.want, tc.calls)
			}
		})
	}
}
