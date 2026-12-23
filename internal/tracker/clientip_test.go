package tracker

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// A proxy's address is in RemoteAddr; the peer's is in the header it sets.
func TestAnnounceStoresTheProxiedAddress(t *testing.T) {
	for label, tc := range map[string]struct {
		trusted string // CLIENT_IP_HEADER
		values  []string
		want    string
	}{
		"not configured":  {"", []string{"203.0.113.7"}, "10.0.0.1:6881"},
		"configured":      {"CF-Connecting-IP", []string{"203.0.113.7"}, "203.0.113.7:6881"},
		"ipv6":            {"CF-Connecting-IP", []string{"2001:db8::7"}, "[2001:db8::7]:6881"},
		"mapped ipv4":     {"CF-Connecting-IP", []string{"::ffff:203.0.113.7"}, "203.0.113.7:6881"},
		"proxy goes last": {"CF-Connecting-IP", []string{"198.51.100.1", "203.0.113.7"}, "203.0.113.7:6881"},
		"header missing":  {"CF-Connecting-IP", nil, "10.0.0.1:6881"},
		"not an address":  {"CF-Connecting-IP", []string{"evil.example"}, "10.0.0.1:6881"},
		"a list":          {"X-Forwarded-For", []string{"198.51.100.1, 203.0.113.7"}, "10.0.0.1:6881"},
		"zone":            {"CF-Connecting-IP", []string{"fe80::1%eth0"}, "10.0.0.1:6881"},
	} {
		t.Run(label, func(t *testing.T) {
			db := setupTest(t)
			defer db.Close()
			t.Setenv("CLIENT_IP_HEADER", tc.trusted)

			req := httptest.NewRequest("GET", buildAnnounceURL(v2Hash, "peer001", "6881"), nil)
			req.RemoteAddr = "10.0.0.1:5000"
			header := tc.trusted
			if header == "" {
				header = "CF-Connecting-IP"
			}
			for _, v := range tc.values {
				req.Header.Add(header, v)
			}
			HandleAnnounce(httptest.NewRecorder(), req)

			peers := State.GetPeers(v2Hash, "someone else", 10)
			if len(peers) != 1 || peers[0] != tc.want {
				t.Errorf("peers = %v, want %s", peers, tc.want)
			}
		})
	}
}

// Behind a proxy every request has the same RemoteAddr, so users must not share
// one rate limit.
func TestRateLimitIsPerProxiedClient(t *testing.T) {
	t.Setenv("CLIENT_IP_HEADER", "CF-Connecting-IP")
	handler := NewRateLimiter(0, 1, 100).LimitMiddleware(func(http.ResponseWriter, *http.Request) {})
	call := func(client string) int {
		req := httptest.NewRequest("GET", "/api/registry", nil)
		req.RemoteAddr = "10.0.0.1:5000"
		req.Header.Set("CF-Connecting-IP", client)
		w := httptest.NewRecorder()
		handler(w, req)
		return w.Code
	}

	got := []int{call("203.0.113.7"), call("203.0.113.8"), call("203.0.113.7")}
	want := []int{http.StatusOK, http.StatusOK, http.StatusTooManyRequests}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("statuses = %v, want %v", got, want)
		}
	}
}
