// Package webserver exposes the photo-viewer index over HTTP so a
// remote browser can list and view every indexed media file.
//
// Media is addressed by ThumbID (sha1 of the absolute path) rather than
// by filesystem path — that keeps the wire format opaque and prevents
// directory-traversal probes from reaching files outside the index.
//
// Layout: server.go (Server, lifecycle, routes), middleware.go (security
// headers, Basic auth + throttle, gzip), gallery.go / sidebar.go (HTML
// gallery pages), people.go (/people, /person, /face), viewer.go (/view),
// api.go (/api/*), media.go (/thumb, /media, /display), hls.go (/hls), and
// assets/ (page CSS/JS, embedded).
package webserver

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dns/photo-viewer/internal/cache"
)

// fileVersion identifies one version of a file for a version-keyed cache: the
// identity the cache keys on (an absolute path, or a thumb id), plus the mtime
// and size that move whenever the bytes change — so an edit or replacement can
// never be served a value computed from the old file.
type fileVersion struct {
	name  string
	mtime int64
	size  int64
}

// shortCacheTTL bounds the small in-memory caches behind the gallery: the trash
// listing, the sidebar aggregate, view counts and child-directory counts. A few
// seconds coalesces a navigation burst — every page render re-derives the same
// scans — without letting counts drift noticeably after an import, a rebuild or
// a GUI-side change. The stale-while-revalidate caches serve the old value
// while one background refresh runs.
const shortCacheTTL = 5 * time.Second

// cacheSweepCap bounds the view-count and child-count caches before the insert
// path sweeps them. Both key on state that grows with browsing (the full
// cache.View, or dir × filter × raw), so a long-lived server would otherwise
// accumulate one entry per distinct view ever rendered — the TTL only marks
// entries stale and overwrites them in place, it never deletes. Past this many
// entries the insert path drops everything the TTL has already made stale in
// one O(n) pass; the cap keeps that pass off the common path.
const cacheSweepCap = 1024

// Server wraps a net/http.Server scoped to one index + thumb store.
// All methods are safe for concurrent use.
type Server struct {
	index       *cache.Index
	store       *cache.ThumbStore
	display     *cache.ThumbStore // larger renditions for /display; may be nil
	libraryRoot string
	trashDir    string // resolved by the caller (cache.TrashDir); "" when no trash

	// faceCacheDir is where /face caches the cropped face avatars. "" disables
	// the route (every request 404s). Set with SetFaceCacheDir before Start.
	faceCacheDir string

	// trash caches the trash listing (entries + id index) so /trash,
	// /thumb/<trash id>, and /media/<trash id> don't stat the dir per request.
	trash ttlCache[struct{}, trashSnapshot]
	// people caches the visible people of /people (UI-07): their covers cost
	// a couple of queries, and the page is read-only.
	people ttlCache[struct{}, []cache.Person]
	// viewCounts caches CountView per View for the gallery header and sidebar.
	viewCounts ttlCache[cache.View, int]
	// childCounts caches CountChildDirsFiltered per (dir, filter, raw) so the
	// gallery's "In <dir>" section, its chip strip and the root sidebar don't
	// rescan the subtree on every page render.
	childCounts ttlCache[childCountKey, map[string]int]
	// years caches the sidebar's per-year totals per filter/raw toggles, keyed
	// on the index generation so a rebuild invalidates it at once (W6-01).
	years ttlCache[sidebarKey, []cache.YearStat]

	// subdirs memoises a directory's immediate child directories, keyed by the
	// directory path with the generation set to its mtime in UnixNano: a dir's
	// mtime moves whenever a child is created, removed or renamed, so a stale
	// listing is dropped at once. The short TTL is the backstop for filesystems
	// whose 2 s mtime resolution (FAT32) hides a same-tick change (W6-B5).
	subdirs ttlCache[string, []string]
	// hlsDurations memoises probed HLS source durations per file version, so a
	// trashed or probe-failed entry doesn't fork ffprobe on every playlist and
	// segment request (W4-06). See hlsDuration.
	hlsDurations ttlCache[fileVersion, float64]

	mu   sync.Mutex
	srv  *http.Server
	addr string // resolved listen address (host:port) once running
	// bindHost is the host the next handler() is built for (WS-1's Host
	// allowlist). Start sets it under mu; tests leave it "" — the strict
	// loopback policy.
	bindHost string

	// HLS on-the-fly transcode state (see hls.go). Lazily initialised by
	// hlsInit so New stays a plain literal. hlsSem bounds concurrent ffmpeg
	// transcodes; hlsInflight is a per-segment singleflight.
	hlsOnce     sync.Once
	hlsSem      chan struct{}
	hlsFlightMu sync.Mutex
	hlsInflight map[string]*hlsFlight

	// hlsSweepAt throttles the segment-cache sweep (see maybeSweepHLS): the
	// cache is walked and evicted back under its size cap at most once per
	// hlsSweepInterval, tied to segment-serving activity. It holds the last
	// sweep's UnixNano and is advanced with CompareAndSwap so concurrent
	// segment completions start at most one sweep.
	hlsSweepAt atomic.Int64

	// infoCache holds /api/info's exiftool metadata + dimensions per file
	// version, so reopening the info panel doesn't fork exiftool again.
	infoCache infoCache
}

// New constructs an idle server. libraryRoot is used to enumerate the
// top-level directory categories and to confine /dir requests to paths
// rooted at the library. display is a second thumb store rooted at
// <cacheDir>/display that produces the larger browser-viewer renditions the
// /display route serves for RAW/HEIC/TIFF/oversized originals (W-03); it may be
// nil, in which case /display serves every original untouched (correct for
// JPEG/PNG, no rendition for RAW/HEIC). trashDir is the soft-delete directory
// the caller resolved with cache.TrashDir (which falls back to <cacheDir>/trash
// on a read-only library, W4-13); "" means no trash. Call Start to bind a port.
func New(index *cache.Index, store, display *cache.ThumbStore, libraryRoot, trashDir string) *Server {
	return &Server{
		index: index, store: store, display: display, libraryRoot: libraryRoot, trashDir: trashDir,
		trash:      ttlCache[struct{}, trashSnapshot]{ttl: shortCacheTTL},
		people:     ttlCache[struct{}, []cache.Person]{ttl: shortCacheTTL},
		viewCounts: ttlCache[cache.View, int]{ttl: shortCacheTTL, sweepAt: cacheSweepCap, swr: true},
		childCounts: ttlCache[childCountKey, map[string]int]{
			ttl: shortCacheTTL, sweepAt: cacheSweepCap, swr: true,
		},
		years:   ttlCache[sidebarKey, []cache.YearStat]{ttl: shortCacheTTL, swr: true},
		subdirs: ttlCache[string, []string]{ttl: shortCacheTTL, sweepAt: cacheSweepCap},
		hlsDurations: ttlCache[fileVersion, float64]{
			ttl: hlsDurationTTL, sweepAt: hlsDurationCacheCap,
		},
	}
}

// SetFaceCacheDir sets the directory /face writes its cached face-crop JPEGs
// into — normally the same <cacheDir> that hosts thumbs/. It must be called
// before Start; an empty dir leaves /face answering 404 (no crop cache to use).
func (s *Server) SetFaceCacheDir(dir string) { s.faceCacheDir = dir }

// Running reports whether the server has an active listener.
func (s *Server) Running() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.srv != nil
}

// Addr returns the bound address (host:port) while running, or "" when stopped.
func (s *Server) Addr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.addr
}

// handler builds the server's full handler chain: the routes, gzip on the
// text routes, basic auth when password is set, and secureHeaders outermost.
// Start serves it; tests use it so they exercise the same chain as production.
func (s *Server) handler(password string) http.Handler {
	mux := http.NewServeMux()
	// gz wraps text routes (HTML pages + JSON APIs) with gzip. The binary
	// routes (/thumb, /media, /hls segments) are left on the raw
	// ResponseWriter: their payloads are already compressed, and http.ServeFile
	// there relies on range requests and the io.ReaderFrom sendfile fast path
	// that a wrapping writer would defeat.
	gz := func(h http.HandlerFunc) http.HandlerFunc { return gzipMiddleware(h).ServeHTTP }
	mux.HandleFunc("GET /{$}", gz(s.galleryOf("all")))
	mux.HandleFunc("GET /favorites", gz(s.galleryOf("favorites")))
	mux.HandleFunc("GET /trash", gz(s.galleryOf("trash")))
	mux.HandleFunc("GET /people", gz(s.handlePeople))
	mux.HandleFunc("GET /person/{id}", gz(s.handlePerson))
	mux.HandleFunc("GET /year/", gz(s.handleYear))
	mux.HandleFunc("GET /dir", gz(s.handleDir))
	mux.HandleFunc("GET /view/{id}", gz(s.handleView))
	mux.HandleFunc("GET /thumb/{id}", s.handleThumb)
	mux.HandleFunc("GET /face/{id}", s.handleFace)
	mux.HandleFunc("GET /media/{id}", s.handleMedia)
	mux.HandleFunc("GET /display/{id}", s.handleDisplay)
	mux.HandleFunc("GET /hls/{id}/{file}", s.handleHLS)
	mux.HandleFunc("GET /api/page", gz(s.handleAPIPage))
	mux.HandleFunc("POST /api/favorite", gz(s.handleAPIFavorite))
	mux.HandleFunc("GET /api/info", gz(s.handleAPIInfo))

	var handler http.Handler = mux
	if password != "" {
		handler = basicAuth(handler, password)
	}
	// Host/Origin allowlist (WS-1) before auth and every route, so a
	// DNS-rebinding page never reaches a handler.
	handler = hostGuard(handler, s.bindHost)
	// Drop clients that stop reading (ML-29): the server has no total
	// WriteTimeout, so a per-write stall deadline is the only bound.
	handler = writeStallDeadline(handler)
	// Outermost wrapper so hardening headers (W-11) land on every response,
	// including the 401/429 that basicAuth returns before the mux is reached.
	handler = secureHeaders(handler)
	return handler
}

// Start binds host:port and serves the index. When password is non-empty the
// routes are wrapped with HTTP Basic auth (username "viewer"). Returns an
// error if the listener can't be opened or the server is already running.
func (s *Server) Start(host string, port int, password string) error {
	s.mu.Lock()
	if s.srv != nil {
		s.mu.Unlock()
		return errors.New("webserver already running")
	}
	addr := fmt.Sprintf("%s:%d", host, port)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		s.mu.Unlock()
		return err
	}
	// net.Listen on "" listens on every interface, so build the LAN Host
	// policy for it, not the loopback one handler() uses for "" in tests.
	s.bindHost = host
	if host == "" {
		s.bindHost = "0.0.0.0"
	}
	srv := &http.Server{
		Handler:      s.handler(password),
		ReadTimeout:  30 * time.Second,
		WriteTimeout: 0, // streaming large videos can exceed any fixed budget
		IdleTimeout:  120 * time.Second,
	}
	s.srv = srv
	s.addr = ln.Addr().String()
	s.mu.Unlock()

	go func() {
		_ = srv.Serve(ln)
		// Clear the state only if it is still ours: a Start issued while
		// this server drained after Stop owns s.srv now (W6-B2).
		s.mu.Lock()
		if s.srv == srv {
			s.srv = nil
			s.addr = ""
		}
		s.mu.Unlock()
	}()
	return nil
}

// shutdownTimeout bounds how long Stop waits for in-flight requests to drain
// gracefully before force-closing the remaining connections. It is effectively
// a constant; it stays a var only so tests can shorten it to exercise the
// timeout→Close path quickly.
//
// Deliberately short: with WriteTimeout: 0 (chosen so long video/HLS streams
// aren't cut by a fixed budget), http.Server.Shutdown never interrupts an
// active connection, so a /media download or HLS stream would otherwise
// outlive an explicit Stop indefinitely. For a personal LAN server, cutting a
// stream the moment the user hits Stop is the right bias (privacy over
// completing the transfer), so 2 s is plenty of grace before the hard close.
var shutdownTimeout = 2 * time.Second

// Stop gracefully shuts down the running server, force-closing any connection
// still active once shutdownTimeout elapses. No-op when stopped.
func (s *Server) Stop() error {
	s.mu.Lock()
	srv := s.srv
	s.srv = nil
	s.addr = ""
	s.mu.Unlock()
	if srv == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	// Shutdown stops accepting and waits for in-flight requests to drain, but
	// it never interrupts an active connection. On timeout (or any other
	// Shutdown error) hard-close the listeners and connections outright so a
	// streaming /media or HLS response actually ends when the user hits Stop,
	// rather than running on with WriteTimeout: 0 after the GUI reports the
	// server stopped (W-02).
	if err := srv.Shutdown(ctx); err != nil {
		return srv.Close()
	}
	return nil
}

// lookupEntry resolves a thumb id to an Entry, checking both the index and
// the trash listing. Used by handlers that should accept either source.
//
// The trash lookup is a single cache read: trashSnap holds one lock for the
// whole snapshot, replacing the old lock/refresh/lock dance (W4-08).
func (s *Server) lookupEntry(id string) (cache.Entry, bool) {
	if e, ok := s.index.GetEntryByThumbID(id); ok {
		return e, true
	}
	e, ok := s.trashSnap().byID[id]
	return e, ok
}

// validID returns true if id is a 40-char lowercase hex string — the shape
// ThumbIDFor produces. Anything else is rejected before touching disk.
func validID(id string) bool {
	if len(id) != 40 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}
