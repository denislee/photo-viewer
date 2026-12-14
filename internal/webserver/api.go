package webserver

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	// Decoders for decodeDimensions (image.DecodeConfig).
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "golang.org/x/image/bmp"
	"golang.org/x/image/tiff"
	_ "golang.org/x/image/webp"

	"github.com/dns/photo-viewer/internal/cache"
	"github.com/dns/photo-viewer/internal/format"
	"github.com/dns/photo-viewer/internal/scan"
)

// cellJSON is the wire shape returned by /api/page. Kept compact since
// 100k-photo libraries will fetch this hundreds of times per session.
type cellJSON struct {
	ID       string `json:"id"`       // ThumbID — drives /thumb/<id> and /view/<id>
	V        int64  `json:"v"`        // source mtime: the /thumb/<id>?v= version (TC-10)
	Name     string `json:"name"`     // basename for the caption + img alt
	Video    bool   `json:"video"`    // adds the "video" badge in the corner
	Favorite bool   `json:"favorite"` // toggles the star badge
}

// handleAPIPage serves the next page of cells as JSON for the
// infinite-scroll fetcher. Query:
// ?from=...&y=...&path=...&p=N&after=<id>
func (s *Server) handleAPIPage(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	vi, ok := s.viewFromQuery(q)
	if !ok {
		http.Error(w, "invalid view", http.StatusBadRequest)
		return
	}
	page := pageNumber(q.Get("p"))

	var entries []cache.Entry
	var hasNext bool
	if vi.kind == "trash" {
		entries, hasNext = pageSlice(s.trashEntries(), page)
	} else {
		// keyset pagination (W4-05) — grid.js sends the last rendered cell's
		// id, which the index resolves to its path, so a deep scroll seeks
		// instead of walking OFFSET rows; p= stays as the fallback (noscript
		// pager, a cursor whose entry has since vanished, and trash, which is
		// an in-memory slice).
		keyset := false
		var raw []cache.Entry
		if after := q.Get("after"); validID(after) {
			if e, ok := s.index.GetEntryByThumbID(after); ok {
				raw = s.index.ListPageAfter(vi.v, e.Path, pageSize+1)
				keyset = true
			}
		}
		if !keyset {
			offset := (page - 1) * pageSize
			// Fetch one extra entry to detect the next page without a CountView scan.
			raw = s.index.ListPage(vi.v, offset, pageSize+1)
		}
		hasNext = len(raw) > pageSize
		if hasNext {
			entries = raw[:pageSize]
		} else {
			entries = raw
		}
	}

	items := make([]cellJSON, 0, len(entries))
	for _, e := range entries {
		items = append(items, cellJSON{
			ID:       e.ThumbID,
			V:        e.ModTime.Unix(),
			Name:     filepath.Base(e.Path),
			Video:    e.Type == scan.TypeVideo,
			Favorite: e.Favorite,
		})
	}
	resp := struct {
		Items   []cellJSON `json:"items"`
		HasNext bool       `json:"hasNext"`
	}{
		Items:   items,
		HasNext: hasNext,
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(resp)
}

// favoriteRequest is the body shape for POST /api/favorite. on sets the
// resulting state; omitted, the flag is toggled.
type favoriteRequest struct {
	ID string `json:"id"`
	On *bool  `json:"on,omitempty"`
}

// favoriteMaxBody caps the POST /api/favorite body. A real request is under
// 100 bytes; the cap stops a client from making the JSON decoder buffer an
// arbitrarily large body (e.g. one giant string field) into memory.
const favoriteMaxBody = 4 << 10

// handleAPIFavorite toggles or sets the favorite flag for a given thumb id.
// Returns the new state so the client can update the UI deterministically.
func (s *Server) handleAPIFavorite(w http.ResponseWriter, r *http.Request) {
	if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		http.Error(w, "unsupported media type", http.StatusUnsupportedMediaType)
		return
	}
	// Browsers append Origin to every non-GET/HEAD request, including
	// same-origin POSTs (per the Fetch standard). Rejecting any non-empty
	// Origin would 403 every real-browser favorite toggle, so treat an
	// Origin whose host matches the page host (r.Host) as same-origin and
	// only reject a genuine cross-origin one. hostGuard (WS-1) has already
	// checked both r.Host and Origin against the bind's Host allowlist, so a
	// DNS-rebound name never gets this far.
	if origin := r.Header.Get("Origin"); origin != "" {
		u, err := url.Parse(origin)
		if err != nil || u.Host != r.Host {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
	}
	secFetch := r.Header.Get("Sec-Fetch-Site")
	if secFetch != "" && secFetch != "same-origin" && secFetch != "none" {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	var req favoriteRequest
	r.Body = http.MaxBytesReader(w, r.Body, favoriteMaxBody)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if !validID(req.ID) {
		http.Error(w, "invalid id", http.StatusBadRequest)
		return
	}
	e, ok := s.index.GetEntryByThumbID(req.ID)
	if !ok {
		http.NotFound(w, r)
		return
	}
	// An explicit "on" is idempotent; an omitted one toggles atomically in
	// SQL, so two quick presses can't both read 0 and both write 1 (WS-4).
	var want bool
	var err error
	if req.On != nil {
		want = *req.On
		err = s.index.SetFavorite(e.Path, want)
	} else {
		want, err = s.index.ToggleFavorite(e.Path)
	}
	if err != nil {
		http.Error(w, "set favorite failed", http.StatusInternalServerError)
		return
	}
	// The caches now serve stale values while revalidating (W5-01), so drop them
	// explicitly: the favorite counts this toggle just changed must not lag.
	// Years don't depend on favorites, so only the view counts are cleared.
	s.viewCounts.clear()
	resp := struct {
		ID       string `json:"id"`
		Favorite bool   `json:"favorite"`
	}{ID: req.ID, Favorite: want}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(resp)
}

// faceJSON is one detected face in /api/info's "faces" array. Box is the
// normalised (0..1) rect the detector recorded for the rendition it ran on, so
// the viewer can overlay it on the displayed image without knowing any pixel
// size. Person is 0 when the face has no identity yet.
type faceJSON struct {
	Box       [4]float64 `json:"box"`
	Name      string     `json:"name"`
	Person    int64      `json:"person"`
	Confirmed bool       `json:"confirmed"`
}

// infoJSON is the wire shape returned by /api/info. Lazily fetched per
// /view/<id> request so opening the viewer doesn't pay the exiftool cost
// up front.
type infoJSON struct {
	ID           string     `json:"id"`
	Name         string     `json:"name"`
	Path         string     `json:"path"`
	Type         string     `json:"type"`
	Size         string     `json:"size"`
	Created      string     `json:"created"`
	Modified     string     `json:"modified"`
	Dimensions   string     `json:"dimensions"`
	Camera       string     `json:"camera"`
	Lens         string     `json:"lens"`
	Aperture     string     `json:"aperture"`
	ShutterSpeed string     `json:"shutter_speed"`
	ISO          string     `json:"iso"`
	FocalLength  string     `json:"focal_length"`
	Favorite     bool       `json:"favorite"`
	Faces        []faceJSON `json:"faces"`
}

// handleAPIInfo returns extended metadata for one entry. The viewer's info
// panel calls this on demand so we don't pay the exiftool cost up front.
func (s *Server) handleAPIInfo(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	if !validID(id) {
		http.Error(w, "invalid id", http.StatusBadRequest)
		return
	}
	e, ok := s.lookupEntry(id)
	if !ok {
		http.NotFound(w, r)
		return
	}
	key := fileVersion{name: e.ThumbID, mtime: e.ModTime.UnixNano(), size: e.Size}
	cached, ok := s.infoCache.get(key)
	if !ok {
		// Dimensions are best-effort: a fast image.DecodeConfig works on
		// regular photos; RAW/HEIC/video would need exiftool again and
		// aren't worth the extra fork for an info-panel value.
		cached = infoVal{mi: mediaInfoFn(e.Path), dims: decodeDimensions(e)}
		s.infoCache.put(key, cached)
	}
	mi := cached.mi

	info := infoJSON{
		ID:           e.ThumbID,
		Name:         filepath.Base(e.Path),
		Path:         s.relPath(e.Path),
		Type:         e.Type.Title(),
		Size:         format.Bytes(e.Size),
		Created:      fmtTimeOr(mi.Created),
		Modified:     e.ModTime.Local().Format("2006-01-02 15:04:05"),
		Dimensions:   cached.dims,
		Camera:       cmp.Or(mi.Camera, "—"),
		Lens:         cmp.Or(mi.Lens, "—"),
		Aperture:     cmp.Or(mi.Aperture, "—"),
		ShutterSpeed: cmp.Or(mi.ShutterSpeed, "—"),
		ISO:          cmp.Or(mi.ISO, "—"),
		FocalLength:  cmp.Or(mi.FocalLength, "—"),
		Favorite:     e.Favorite,
	}
	// Faces are computed outside the metadata cache on every request: a rename
	// or a confirm happens in the GUI at any moment, and infoVal is keyed by
	// file version (which no face write moves), so caching them there would
	// serve a stale name until the file itself changed.
	info.Faces = s.photoFaces(e.Path)

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(info)
}

// photoFaces returns the faces of path for /api/info, left to right.
// Ignored faces (assign "ignored") and rows without a normalised box (written
// before schema v9) are left out: there is nothing to draw for them.
func (s *Server) photoFaces(path string) []faceJSON {
	out := []faceJSON{}
	faces, err := s.index.FacesInPhoto(path)
	if err != nil {
		return out
	}
	for _, f := range faces {
		if !cache.HasNBox(f.NBox) || f.Assign == cache.AssignIgnored {
			continue
		}
		var pid int64
		if f.PersonID.Valid {
			pid = f.PersonID.Int64
		}
		out = append(out, faceJSON{
			Box:       f.NBox,
			Name:      f.PersonName,
			Person:    pid,
			Confirmed: f.Assign == cache.AssignUser,
		})
	}
	return out
}

// fmtTimeOr formats a capture timestamp for the info panel, or "—" when the
// metadata had none.
func fmtTimeOr(t time.Time) string {
	if t.IsZero() {
		return "—"
	}
	return t.Local().Format("2006-01-02 15:04:05")
}

// decodeDimensions returns "WxH" for normal photo formats. RAW/HEIC/video
// need a heavier decoder and aren't worth the cost for an info panel; they
// get "—".
func decodeDimensions(e cache.Entry) string {
	if e.Type != scan.TypePhoto {
		return "—"
	}
	f, err := os.Open(e.Path)
	if err != nil {
		return "—"
	}
	defer f.Close()
	// image.DecodeConfig wraps f in a bufio.Reader, which hides its ReaderAt
	// from x/image/tiff and makes it buffer up to the IFD — 72 ms / 118 MB on
	// a 48 MB TIFF (W5-04). tiff.DecodeConfig reads the IFD directly when the
	// file is an io.ReaderAt, so hand TIFFs to it unwrapped.
	var cfg image.Config
	switch strings.ToLower(filepath.Ext(e.Path)) {
	case ".tif", ".tiff":
		cfg, err = tiff.DecodeConfig(f)
	default:
		cfg, _, err = image.DecodeConfig(f)
	}
	if err != nil {
		return "—"
	}
	return fmt.Sprintf("%d × %d", cfg.Width, cfg.Height)
}
