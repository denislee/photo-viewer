// Package debugpprof starts the opt-in profiling endpoint the GUI and pv-scan
// share. It lives apart from cliutil so binaries that never profile do not link
// net/http/pprof.
package debugpprof

import (
	"log"
	"net"
	"net/http"
	"net/http/pprof"
	"os"
)

// Env names the environment variable that turns on the profiling
// endpoint: PV_PPROF=localhost:6060 (ML-34). Unset, nothing listens.
const Env = "PV_PPROF"

// StartFromEnv serves net/http/pprof on the address in $PV_PPROF, off by
// default, and returns the bound address ("" when disabled). It serves a
// private mux. (Importing net/http/pprof also registers the handlers on
// http.DefaultServeMux, which nothing in this program serves: the web server
// builds its own mux.) Bind it to localhost: a profile exposes memory contents.
func StartFromEnv() (string, error) {
	addr := os.Getenv(Env)
	if addr == "" {
		return "", nil
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return "", err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	go func() { _ = http.Serve(ln, mux) }()
	log.Printf("pprof: serving on http://%s/debug/pprof/", ln.Addr())
	return ln.Addr().String(), nil
}
