package webserver

import (
	"net/http"
	"os"
	"strings"
	"testing"
)

// TestHostGuardRejectsRebinding pins WS-1: a DNS-rebinding page (its own name
// resolved to 127.0.0.1) must not reach any route of a loopback-bound server,
// while the loopback names a local browser really uses still work.
func TestHostGuardRejectsRebinding(t *testing.T) {
	_, ts, cleanup := fixture(t, 3)
	defer cleanup()

	do := func(method, path, host, origin string) int {
		t.Helper()
		var body *strings.Reader
		if method == http.MethodPost {
			body = strings.NewReader(`{"id":"` + strings.Repeat("a", 40) + `","on":true}`)
		} else {
			body = strings.NewReader("")
		}
		req, err := http.NewRequest(method, ts.URL+path, body)
		if err != nil {
			t.Fatal(err)
		}
		if host != "" {
			req.Host = host
		}
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if method == http.MethodPost {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}

	for _, path := range []string{"/", "/api/page?from=all", "/people", "/api/info?id=" + strings.Repeat("a", 40)} {
		if got := do(http.MethodGet, path, "evil.example:8080", ""); got != http.StatusMisdirectedRequest {
			t.Errorf("GET %s with rebound Host = %d, want 421", path, got)
		}
	}
	if got := do(http.MethodPost, "/api/favorite", "evil.example:8080", "http://evil.example:8080"); got != http.StatusMisdirectedRequest {
		t.Errorf("POST /api/favorite with rebound Host = %d, want 421", got)
	}
	// A foreign Origin on an allowed Host (cross-site fetch) is refused too.
	if got := do(http.MethodGet, "/api/page?from=all", "", "http://evil.example"); got != http.StatusForbidden {
		t.Errorf("GET /api/page with foreign Origin = %d, want 403", got)
	}
	for _, host := range []string{"", "localhost:8080", "LOCALHOST", "127.0.0.1", "[::1]:8080"} {
		if got := do(http.MethodGet, "/", host, ""); got != http.StatusOK {
			t.Errorf("GET / with Host %q = %d, want 200", host, got)
		}
	}
}

// TestHostGuardOnStart checks the production path: Start builds the guard for
// the host it binds, so a loopback server refuses a rebound name.
func TestHostGuardOnStart(t *testing.T) {
	s, _, cleanup := fixture(t, 1)
	defer cleanup()
	if err := s.Start("127.0.0.1", 0, ""); err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	for host, want := range map[string]int{"evil.example": http.StatusMisdirectedRequest, "localhost": http.StatusOK} {
		req, _ := http.NewRequest(http.MethodGet, "http://"+s.Addr()+"/", nil)
		req.Host = host
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("Host %q = %d, want %d", host, resp.StatusCode, want)
		}
	}
}

func TestHostAllowed(t *testing.T) {
	hn, _ := os.Hostname()
	cases := []struct {
		bind, host string
		want       bool
	}{
		{"127.0.0.1", "127.0.0.1:8080", true},
		{"127.0.0.1", "localhost", true},
		{"127.0.0.1", "localhost.:8080", true},
		{"127.0.0.1", "[::1]:8080", true},
		{"127.0.0.1", "192.168.1.5:8080", false},
		{"127.0.0.1", "evil.example", false},
		{"127.0.0.1", "", false},
		{"", "evil.example", false},
		{"0.0.0.0", "192.168.1.5:8080", true},
		{"0.0.0.0", "[fe80::1]:8080", true},
		{"0.0.0.0", "myhost.local:8080", true},
		{"0.0.0.0", "evil.example:8080", false},
		{"0.0.0.0", "localhost", true},
		{"192.168.1.5", "192.168.1.5", true},
	}
	if hn != "" {
		cases = append(cases, struct {
			bind, host string
			want       bool
		}{"0.0.0.0", hn + ":8080", true})
	}
	for _, c := range cases {
		if got := hostAllowed(c.bind, c.host); got != c.want {
			t.Errorf("hostAllowed(%q, %q) = %v, want %v", c.bind, c.host, got, c.want)
		}
	}
}
