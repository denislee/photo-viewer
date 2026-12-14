package webserver

import (
	"fmt"
	"mime"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/dns/photo-viewer/internal/cache"
)

// entryParam resolves the {id} path value to an index (or trash) entry,
// answering 404 itself when the id is malformed or unknown.
func (s *Server) entryParam(w http.ResponseWriter, r *http.Request) (cache.Entry, bool) {
	id := r.PathValue("id")
	if !validID(id) {
		http.NotFound(w, r)
		return cache.Entry{}, false
	}
	e, ok := s.lookupEntry(id)
	if !ok {
		http.NotFound(w, r)
		return cache.Entry{}, false
	}
	return e, true
}

// handleThumb serves the cached thumbnail JPEG for /thumb/<id>.
// Generates on demand through the ThumbStore so unseen thumbs are created
// the same way the GUI would, but at background priority and under the
// request's context (B-14): a remote browser scrolling fast never queues
// ahead of the GUI, and a request whose client left stops waiting for a slot.
func (s *Server) handleThumb(w http.ResponseWriter, r *http.Request) {
	// Resolve the entry before the conditional check so the ETag can fold in
	// the source mtime — cheap now that GetEntryByThumbID is index-backed
	// (I-08). The old ETag was the bare thumb id (== sha1 of the path), so it
	// never changed when a file was edited in place and remote browsers 304'd
	// on the stale thumb forever. Keying on mtime as well means an edit yields
	// a fresh ETag and the next revalidation fetches the regenerated thumb.
	e, ok := s.entryParam(w, r)
	if !ok {
		return
	}
	etag := mtimeETag(e)
	cc := versionedCacheControl(r, e, thumbCacheControl)
	if notModified(w, r, etag, cc) {
		return
	}
	thumbPath, err := s.store.PathCtx(r.Context(), e, cache.PrioBackground)
	if err != nil {
		if r.Context().Err() != nil {
			return // the client left; nobody reads a response
		}
		http.Error(w, "thumbnail unavailable", http.StatusInternalServerError)
		return
	}
	serveVersioned(w, r, thumbPath, "image/jpeg", cc, etag)
}

// handleMedia serves the original media file for /media/<id>. Uses
// http.ServeFile so range requests are honored (important for video).
func (s *Server) handleMedia(w http.ResponseWriter, r *http.Request) {
	e, ok := s.entryParam(w, r)
	if !ok {
		return
	}
	w.Header().Set("Content-Type", mimeFor(e.Path)) // never sniffed (WS-5)
	w.Header().Set("Cache-Control", "private, max-age=3600")
	// Make browser save with the original filename instead of the opaque id.
	w.Header().Set("Content-Disposition",
		mime.FormatMediaType("inline", map[string]string{"filename": filepath.Base(e.Path)}))
	http.ServeFile(w, r, e.Path)
}

// displayPassThroughExts are the extensions a mainstream browser renders
// natively in an <img>. A small original in one of these formats is served
// as-is by /display; anything else (RAW/HEIC/TIFF) — and any oversized member
// of this set — gets a JPEG rendition instead.
var displayPassThroughExts = map[string]bool{
	".jpg": true, ".jpeg": true, ".png": true, ".webp": true, ".gif": true,
}

// displayPassThroughMaxBytes is the size ceiling under which a natively-
// renderable original is passed through untouched. Above it, even a plain
// JPEG is downscaled to a ~2048 px rendition — a phone screen can't tell the
// difference, and a multi-MB original is pure wasted bandwidth. 3 MiB keeps
// ordinary web-sized photos direct while catching full-resolution camera
// JPEGs.
const displayPassThroughMaxBytes = 3 << 20

// thumbCacheControl is handleThumb's Cache-Control for an unversioned URL.
// Cacheable for a day and revalidated against the mtime-keyed ETag, so a
// reload picks up edits. "private", not "public": the server sits behind
// basic auth and serves personal photos, so no shared cache may keep them
// (TC-10).
const thumbCacheControl = "private, max-age=86400"

// immutableCacheControl is served for a versioned URL (/thumb/<id>?v=<mtime>)
// whose version matches the entry: those bytes can never change under that
// URL — an edit changes the mtime, so the page links a new URL — so the
// browser keeps them a year without revalidating, instead of one 304 round
// trip per cell per day (TC-10).
const immutableCacheControl = "private, max-age=31536000, immutable"

// versionedCacheControl picks immutableCacheControl when the request carries
// the entry's current version (?v=<mtime unix>), and fallback otherwise: an
// unversioned URL, or a stale page linking an older version, keeps the
// revalidating ETag flow.
func versionedCacheControl(r *http.Request, e cache.Entry, fallback string) string {
	if v := r.URL.Query().Get("v"); v != "" && v == strconv.FormatInt(e.ModTime.Unix(), 10) {
		return immutableCacheControl
	}
	return fallback
}

// versionedURL is route + id with the entry's version, the form pages link so
// responses can be cached as immutable (TC-10).
func versionedURL(route string, e cache.Entry) string {
	return route + e.ThumbID + "?v=" + strconv.FormatInt(e.ModTime.Unix(), 10)
}

// displayCacheControl matches handleThumb's: cacheable for a day but revalidated
// against the mtime-keyed ETag, so an in-place source edit is picked up.
const displayCacheControl = "private, max-age=86400"

// mtimeETag is the validator for responses derived from one version of an
// entry: the thumb id plus the source mtime, so an in-place edit yields a new
// tag.
func mtimeETag(e cache.Entry) string {
	return fmt.Sprintf(`"%s-%d"`, e.ThumbID, e.ModTime.Unix())
}

// notModified answers a conditional GET: when If-None-Match matches etag it
// writes a 304 carrying etag and cacheControl and returns true. On a miss it
// writes nothing, leaving the caller to set the same headers on its 200 (so an
// error response never carries cache headers).
func notModified(w http.ResponseWriter, r *http.Request, etag, cacheControl string) bool {
	if !etagMatches(r.Header.Get("If-None-Match"), etag) {
		return false
	}
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", cacheControl)
	w.WriteHeader(http.StatusNotModified)
	return true
}

// versionHeaders stamps the Content-Type / Cache-Control / ETag triple shared by
// every response derived from one version of an entry or file. An empty ct or
// etag leaves that header unset.
func versionHeaders(w http.ResponseWriter, ct, cc, etag string) {
	if ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.Header().Set("Cache-Control", cc)
	if etag != "" {
		w.Header().Set("ETag", etag)
	}
}

// serveVersioned stamps the version headers and streams path through
// http.ServeFile, which keeps range requests (video seeks) working.
func serveVersioned(w http.ResponseWriter, r *http.Request, path, ct, cc, etag string) {
	versionHeaders(w, ct, cc, etag)
	http.ServeFile(w, r, path)
}

// etagMatches reports whether an If-None-Match header value matches etag,
// per RFC 7232 §3.2: a comma-separated list of entity tags compared weakly
// (a W/ prefix is ignored), or "*" for any current representation.
func etagMatches(ifNoneMatch, etag string) bool {
	etag = strings.TrimPrefix(etag, "W/")
	for tag := range strings.SplitSeq(ifNoneMatch, ",") {
		tag = strings.TrimSpace(tag)
		if tag == "*" || strings.TrimPrefix(tag, "W/") == etag {
			return true
		}
	}
	return false
}

// handleDisplay serves a browser-renderable image for /display/<id>. For a
// small original in a format browsers render natively (JPEG/PNG/WebP/GIF) it
// passes the bytes straight through; otherwise — RAW, HEIC, TIFF, or an
// oversized JPEG — it serves a cached ~2048 px JPEG rendition produced by the
// display store (which reuses the thumb pipeline at DisplaySize). The viewer's
// <img src> points here so RAW/HEIC render at all and plain photos ship a
// downscaled copy instead of the full-resolution original (W-03); /media stays
// the download-original / video route. The ETag folds in the source mtime
// exactly like handleThumb, so editing the file in place invalidates any
// cached response.
func (s *Server) handleDisplay(w http.ResponseWriter, r *http.Request) {
	e, ok := s.entryParam(w, r)
	if !ok {
		return
	}
	etag := mtimeETag(e)
	cc := versionedCacheControl(r, e, displayCacheControl)
	if notModified(w, r, etag, cc) {
		return
	}

	// Pass through a small, natively-renderable original untouched — a browser
	// renders it directly, so a rendition would only add a decode/encode round
	// trip for no visual gain. Also the fallback when no display store is wired
	// (a RAW would still be un-renderable, but there's nothing better to serve).
	ext := strings.ToLower(filepath.Ext(e.Path))
	if s.display == nil || (displayPassThroughExts[ext] && e.Size < displayPassThroughMaxBytes) {
		serveVersioned(w, r, e.Path, mimeFor(e.Path), cc, etag)
		return
	}

	renditionPath, err := s.display.PathCtx(r.Context(), e, cache.PrioBackground)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		http.Error(w, "display rendition unavailable", http.StatusInternalServerError)
		return
	}
	serveVersioned(w, r, renditionPath, "image/jpeg", cc, etag)
}

// needsHLS reports whether a video's container should be served via the
// on-the-fly HLS transcode rather than streamed directly. mp4/m4v/mov are
// the containers Safari/iOS decode natively, so they go direct; everything
// else the scanner recognises as video (mkv, webm, avi, mts, m2ts) is
// undecodable in a <video> tag and must be transcoded. HEVC inside an mp4
// is the one case this misses — if that surfaces, add a codec probe here.
func needsHLS(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".mp4", ".m4v", ".mov":
		return false
	default:
		return true
	}
}

// mimeFor returns the content type for path's extension, and
// application/octet-stream for anything it doesn't know (RAW, unusual video
// containers). It never returns "": with the header unset http.ServeFile falls
// back to mime.TypeByExtension and then to server-side http.DetectContentType
// sniffing, which X-Content-Type-Options: nosniff cannot stop — a crafted
// x.dng starting with "<html><script>" would be served as text/html (WS-5).
func mimeFor(path string) string {
	ext := strings.ToLower(filepath.Ext(path))
	switch ext {
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".png":
		return "image/png"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	case ".bmp":
		return "image/bmp"
	case ".tif", ".tiff":
		return "image/tiff"
	case ".heic", ".heif":
		return "image/heic"
	case ".mp4", ".m4v":
		return "video/mp4"
	case ".mov":
		return "video/quicktime"
	case ".webm":
		return "video/webm"
	case ".mkv":
		return "video/x-matroska"
	case ".avi":
		return "video/x-msvideo"
	case ".avif":
		return "image/avif"
	case ".3gp":
		return "video/3gpp"
	case ".mts", ".m2ts":
		return "video/mp2t"
	case ".mpg", ".mpeg":
		return "video/mpeg"
	}
	return "application/octet-stream"
}
