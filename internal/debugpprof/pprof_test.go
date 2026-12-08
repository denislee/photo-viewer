package debugpprof

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

// TestStartFromEnv: PV_PPROF unset starts nothing; set, the heap profile
// index is served on the given address.
func TestStartFromEnv(t *testing.T) {
	t.Setenv(Env, "")
	if addr, err := StartFromEnv(); addr != "" || err != nil {
		t.Fatalf("unset: got %q, %v; want nothing started", addr, err)
	}

	t.Setenv(Env, "127.0.0.1:0")
	addr, err := StartFromEnv()
	if err != nil || addr == "" {
		t.Fatalf("StartFromEnv: %q, %v", addr, err)
	}
	resp, err := http.Get("http://" + addr + "/debug/pprof/heap?debug=1")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || !strings.Contains(string(body), "heap profile") {
		t.Fatalf("heap profile: status %d, body %.80q", resp.StatusCode, body)
	}
}
