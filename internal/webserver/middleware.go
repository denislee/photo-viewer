package webserver

import (
	"compress/gzip"
	"crypto/subtle"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// contentSecurityPolicy is the CSP served on every response (W-11). The pages
// are fully self-contained: a single inline <style> block in <head>
// (style-src 'unsafe-inline'), inline <script> blocks for the grid/viewer
// keybindings and the HLS src picker (script-src 'unsafe-inline'), and
// <img>/<video> sources that are all same-origin /thumb, /media, /display
// and /hls URLs.
// No external host, font, or XHR target is ever loaded, so pinning every fetch
// directive to 'self' costs the pages nothing while blocking any injected
// off-origin resource. object-src 'none', base-uri 'self', form-action 'self'
// and frame-ancestors 'none' cover the directives that don't fall back to
// default-src; the last stops another page framing the gallery to clickjack
// the favorite/delete controls (W-17).
const contentSecurityPolicy = "default-src 'self'; script-src 'self' 'unsafe-inline'; " +
	"style-src 'self' 'unsafe-inline'; img-src 'self'; media-src 'self'; " +
	"object-src 'none'; base-uri 'self'; form-action 'self'; frame-ancestors 'none'"

// secureHeaders wraps next so every response carries hardening headers (W-11).
// X-Content-Type-Options: nosniff stops the browser from MIME-sniffing a
// response; it does nothing about server-side sniffing, so /media and /display
// always set an explicit Content-Type (application/octet-stream for RAW and
// unknown extensions, see mimeFor) rather than letting http.ServeFile run
// http.DetectContentType (WS-5). The CSP and Referrer-Policy are meaningful on the HTML documents;
// setting them on binary/JSON responses too is harmless — a directly fetched
// image is not a document that loads sub-resources — and keeps the middleware a
// single unconditional header write with no Content-Type-dependent branching.
// Installed as the outermost wrapper so 401/429 responses are hardened too.
func secureHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Content-Security-Policy", contentSecurityPolicy)
		// frame-ancestors 'none' above, for browsers that predate it.
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}

// hostGuard rejects requests whose Host header (or Origin, when one is sent) is
// not a name this server can legitimately be reached by (WS-1). Without it a
// DNS-rebinding page — evil.example re-pointed at 127.0.0.1 — is same-origin
// with the gallery and can read every page, every /media original and POST
// /api/favorite, since a loopback bind needs no password. bindHost is the host
// Start listened on ("" in tests, treated as loopback: the strict policy). A
// rejected request gets 421 Misdirected Request before any route runs.
func hostGuard(next http.Handler, bindHost string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !hostAllowed(bindHost, r.Host) {
			http.Error(w, "misdirected request", http.StatusMisdirectedRequest)
			return
		}
		// A cross-origin page that does reach us (e.g. a rebound name on a
		// LAN bind) is told off by Origin, which browsers send on every
		// POST and on cross-origin fetches. "null" and unparsable values are
		// left to the handlers (the favorite endpoint rejects them).
		if origin := r.Header.Get("Origin"); origin != "" && origin != "null" {
			if u, err := url.Parse(origin); err == nil && u.Host != "" && !hostAllowed(bindHost, u.Host) {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// isLoopbackHost reports whether h (no port) names the loopback interface.
func isLoopbackHost(h string) bool {
	if h == "" || strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// hostAllowed reports whether hostport (a Host header or an Origin's host,
// port optional) is acceptable for a server bound to bindHost:
//   - loopback bind ("", 127.0.0.1, localhost, ::1): only localhost and
//     loopback IP literals, any port;
//   - any other bind (0.0.0.0, a LAN IP): any IP literal, localhost, the bind
//     host itself, this machine's hostname (short or full) and mDNS *.local
//     names. Arbitrary DNS names — the rebinding vector — are refused.
func hostAllowed(bindHost, hostport string) bool {
	h := hostport
	if host, _, err := net.SplitHostPort(hostport); err == nil {
		h = host
	}
	h = strings.TrimSuffix(strings.TrimSuffix(strings.TrimPrefix(h, "["), "]"), ".")
	h = strings.ToLower(h)
	if h == "" {
		return false
	}
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	if isLoopbackHost(bindHost) {
		return ip != nil && ip.IsLoopback()
	}
	if ip != nil {
		return true
	}
	if strings.HasSuffix(h, ".local") || strings.EqualFold(h, bindHost) {
		return true
	}
	if name, err := os.Hostname(); err == nil && name != "" {
		name = strings.ToLower(name)
		short, _, _ := strings.Cut(name, ".")
		if h == name || h == short {
			return true
		}
	}
	return false
}

// Auth brute-force throttle (W-11). basicAuth admits at most authFailBurst
// wrong-password attempts per remote IP before answering 429 instead of 401,
// refilling one slot every authFailWindow/authFailBurst. Only requests that
// actually present a wrong password consume the budget — the credential-less
// first request of a browser's Basic-auth handshake does not — and a correct
// password clears the IP's record.
const (
	authFailBurst  = 10
	authFailWindow = time.Minute
)

// authThrottle bounds password guessing without leaking a map entry per
// attacker IP forever (mirrors the ttlCache sweep, W-07): an IP idle for
// a full refill window carries no state — its bucket has refilled to capacity,
// making it indistinguishable from a fresh one — so the insert path sweeps such
// entries once the map grows past authThrottleSweepAt. A hard cap stops growth
// under a distinct-IP flood; past it new IPs simply aren't tracked (they still
// need the password, they just skip throttling — fail open on tracking, never
// on auth).
const (
	authThrottleSweepAt = 1024
	authThrottleHardCap = 4096
)

type authBucket struct {
	tokens float64
	last   time.Time
}

type authThrottle struct {
	mu      sync.Mutex
	buckets map[string]*authBucket
}

func newAuthThrottle() *authThrottle {
	return &authThrottle{buckets: make(map[string]*authBucket)}
}

// allowFailure records one wrong-password attempt from ip and reports whether
// it is still within budget (true → answer 401; false → throttled, answer 429).
func (t *authThrottle) allowFailure(ip string) bool {
	now := time.Now()
	rate := float64(authFailBurst) / authFailWindow.Seconds() // tokens per second

	t.mu.Lock()
	defer t.mu.Unlock()
	b, ok := t.buckets[ip]
	if !ok {
		if len(t.buckets) >= authThrottleSweepAt {
			t.sweepLocked(now)
		}
		if len(t.buckets) >= authThrottleHardCap {
			return true // map saturated with active offenders; don't grow it
		}
		b = &authBucket{tokens: authFailBurst, last: now}
		t.buckets[ip] = b
	} else {
		b.tokens += now.Sub(b.last).Seconds() * rate
		if b.tokens > authFailBurst {
			b.tokens = authFailBurst
		}
		b.last = now
	}
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// reset clears any failure record for ip after a successful auth.
func (t *authThrottle) reset(ip string) {
	t.mu.Lock()
	delete(t.buckets, ip)
	t.mu.Unlock()
}

// sweepLocked drops buckets idle long enough to have refilled to capacity;
// such entries are behaviourally identical to being absent. Caller holds mu.
func (t *authThrottle) sweepLocked(now time.Time) {
	for ip, b := range t.buckets {
		if now.Sub(b.last) >= authFailWindow {
			delete(t.buckets, ip)
		}
	}
}

// clientIP is r.RemoteAddr with the port stripped, so the throttle keys on the
// host regardless of the ephemeral source port each connection uses.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// basicAuth wraps next so that every request must present the configured
// password via HTTP Basic auth. The username is fixed ("viewer") — browsers
// require one for the dialog but it carries no security on its own. Wrong
// passwords are rate-limited per remote IP (W-11) so LAN-speed guessing trips a
// 429 after authFailBurst misses; the compare is constant-time with no length
// short-circuit (subtle.ConstantTimeCompare already returns 0 for a mismatched
// length, so there is nothing to gain from leaking it first).
func basicAuth(next http.Handler, password string) http.Handler {
	pw := []byte(password)
	throttle := newAuthThrottle()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, given, ok := r.BasicAuth()
		if ok && subtle.ConstantTimeCompare([]byte(given), pw) == 1 {
			throttle.reset(clientIP(r))
			next.ServeHTTP(w, r)
			return
		}
		// A presented-but-wrong password is a real guess; count it against the
		// IP's budget. A missing credential (ok == false) is the browser's
		// normal pre-auth request, so it gets a plain 401 without consuming the
		// budget — otherwise every legitimate first page load would burn a slot.
		if ok && !throttle.allowFailure(clientIP(r)) {
			w.Header().Set("Retry-After", strconv.Itoa(int(authFailWindow.Seconds())))
			http.Error(w, "too many requests", http.StatusTooManyRequests)
			return
		}
		w.Header().Set("WWW-Authenticate", `Basic realm="photo-viewer"`)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	})
}

// gzipPool recycles gzip.Writer values across responses. A gzip.Writer carries
// ~1 MB of deflate state, so allocating one per response dominated small
// replies (W4-01): a few-hundred-byte JSON answer cost a megabyte of allocation
// and the GC work that goes with it. Writers are Reset before reuse and only
// returned to the pool once Close has flushed them.
var gzipPool = sync.Pool{
	New: func() any {
		// BestSpeed: about 2x faster than the default level for 1-2 KB more
		// per page, and these responses are small and generated per request
		// (W5-05). NewWriterLevel only fails on an invalid level.
		gz, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
		return gz
	},
}

// gzipMiddleware wraps next so text responses are gzip-compressed when the
// client advertises support. The ~50 KB gallery HTML and the infinite-scroll
// JSON compress roughly 5×, which matters on the phone-over-WiFi use case this
// server targets. Whether to compress is decided from the Content-Type the
// handler sets (see gzipResponseWriter), so binary responses accidentally
// routed through here still pass straight through.
func gzipMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			next.ServeHTTP(w, r)
			return
		}
		gw := &gzipResponseWriter{ResponseWriter: w}
		defer gw.Close() //nolint:errcheck // the response is already committed; nothing to report to
		next.ServeHTTP(gw, r)
	})
}

// gzipResponseWriter compresses the body only when the handler's declared
// Content-Type is a text payload worth compressing (text/html, application/
// json). It decides lazily at the first WriteHeader/Write so it can read the
// Content-Type the handler set; anything else — images, video, an empty 304 —
// passes through uncompressed with headers untouched.
type gzipResponseWriter struct {
	http.ResponseWriter
	gz          *gzip.Writer
	wroteHeader bool
}

func (g *gzipResponseWriter) WriteHeader(status int) {
	if g.wroteHeader {
		return
	}
	g.wroteHeader = true
	ct := g.Header().Get("Content-Type")
	if g.Header().Get("Content-Encoding") == "" &&
		(strings.HasPrefix(ct, "text/html") || strings.HasPrefix(ct, "application/json")) {
		// Length changes once compressed; drop the handler's declared length so
		// net/http switches to chunked framing.
		g.Header().Del("Content-Length")
		g.Header().Set("Content-Encoding", "gzip")
		g.Header().Add("Vary", "Accept-Encoding")
		gz := gzipPool.Get().(*gzip.Writer)
		gz.Reset(g.ResponseWriter)
		g.gz = gz
	}
	g.ResponseWriter.WriteHeader(status)
}

func (g *gzipResponseWriter) Write(b []byte) (int, error) {
	if !g.wroteHeader {
		// Mirror net/http's implicit 200 on first Write so the Content-Type
		// sniff above runs against the header the handler has already set.
		g.WriteHeader(http.StatusOK)
	}
	if g.gz != nil {
		return g.gz.Write(b)
	}
	return g.ResponseWriter.Write(b)
}

// Flush implements http.Flusher so a streaming handler behind the middleware
// reaches the client (W3-07). Without it the wrapper hid the underlying
// ResponseWriter's Flusher and every chunk sat in the deflate buffer until the
// handler returned; http.ResponseController.Flush would then fall back to
// "not supported" as well.
func (g *gzipResponseWriter) Flush() {
	if !g.wroteHeader {
		g.WriteHeader(http.StatusOK)
	}
	if g.gz != nil {
		_ = g.gz.Flush()
	}
	if f, ok := g.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap returns the underlying ResponseWriter, letting http.ResponseController
// reach it (SetWriteDeadline, Hijack, and other optional interfaces this wrapper
// does not forward itself).
func (g *gzipResponseWriter) Unwrap() http.ResponseWriter { return g.ResponseWriter }

// Close flushes and finishes the gzip stream and returns the writer to the pool.
// A no-op when the response was not compressed. Called via defer by
// gzipMiddleware.
func (g *gzipResponseWriter) Close() error {
	if g.gz != nil {
		err := g.gz.Close()
		// Drop the reference to this response's writer before pooling, so an
		// idle pooled gzip.Writer does not pin a finished response (ML-29).
		g.gz.Reset(io.Discard)
		gzipPool.Put(g.gz)
		g.gz = nil
		return err
	}
	return nil
}

// writeStallTimeout is how long one write to a client may block before the
// connection is dropped (ML-29). The server runs with WriteTimeout 0 so a long
// video stream is never cut by a total budget; this per-write deadline instead
// catches a client that stopped reading, which used to keep its goroutine, fd
// and buffers forever. A var only so tests can shrink it.
var writeStallTimeout = 60 * time.Second

// stallChunk is the most a single ReadFrom pass sends under one write
// deadline, so a multi-GB sendfile is re-armed as it progresses instead of
// being cut writeStallTimeout after it started.
const stallChunk = 1 << 20

// writeStallDeadline re-arms the connection's write deadline before every
// write, so a stalled client is disconnected after writeStallTimeout while a
// steady stream of any length keeps going.
func writeStallDeadline(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sw := &stallWriter{ResponseWriter: w, rc: http.NewResponseController(w)}
		// Replace a deadline a previous request on this keep-alive connection
		// left behind, so nothing the server writes for this one inherits it.
		sw.arm()
		next.ServeHTTP(sw, r)
	})
}

type stallWriter struct {
	http.ResponseWriter
	rc *http.ResponseController
}

func (w *stallWriter) arm() { _ = w.rc.SetWriteDeadline(time.Now().Add(writeStallTimeout)) }

func (w *stallWriter) WriteHeader(status int) {
	w.arm()
	w.ResponseWriter.WriteHeader(status)
}

func (w *stallWriter) Write(p []byte) (int, error) {
	w.arm()
	return w.ResponseWriter.Write(p)
}

// FlushError lets http.ResponseController (and the gzip middleware's Flush)
// flush through the wrapper under a fresh deadline.
func (w *stallWriter) FlushError() error {
	w.arm()
	return http.NewResponseController(w.ResponseWriter).Flush()
}

// Flush implements http.Flusher for callers that type-assert it.
func (w *stallWriter) Flush() { _ = w.FlushError() }

// Unwrap exposes the underlying ResponseWriter to http.ResponseController.
func (w *stallWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// ReadFrom keeps net/http's sendfile fast path (http.ServeContent copies a file
// with io.CopyN, i.e. ReadFrom(*io.LimitedReader{R: *os.File})) while
// re-arming the deadline every stallChunk bytes. A LimitedReader is split into
// single-level LimitedReaders over the same source, the one shape the kernel
// sendfile path still recognises.
func (w *stallWriter) ReadFrom(src io.Reader) (int64, error) {
	rf, ok := w.ResponseWriter.(io.ReaderFrom)
	if !ok {
		return io.Copy(writerOnly{w}, src)
	}
	inner, remain := src, int64(-1)
	if lr, ok := src.(*io.LimitedReader); ok {
		inner, remain = lr.R, lr.N
	}
	var total int64
	for remain != 0 {
		n := int64(stallChunk)
		if remain > 0 && remain < n {
			n = remain
		}
		w.arm()
		written, err := rf.ReadFrom(&io.LimitedReader{R: inner, N: n})
		total += written
		if remain > 0 {
			remain -= written
		}
		if err != nil {
			return total, err
		}
		if written < n {
			break // source exhausted
		}
	}
	if lr, ok := src.(*io.LimitedReader); ok {
		lr.N = remain
		if remain < 0 {
			lr.N = 0
		}
	}
	return total, nil
}

// writerOnly hides every method but Write, so io.Copy cannot recurse into
// ReadFrom.
type writerOnly struct{ io.Writer }
