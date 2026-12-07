package api

import (
	"context"
	"errors"
	"log"
	"net"
	"os"
	"strings"
	"testing"

	"github.com/bragibooks/bragibooks/internal/audio"
	"github.com/bragibooks/bragibooks/internal/audiobookdb"
)

// ── coverDerivativeURL ───────────────────────────────────────────────────

// TestCoverDerivativeURL pins the derivative suffix swap: a bare base key
// or an already-sized derivative gets the requested size appended; the
// original/empty size returns the key unchanged; a foreign absolute URL
// passes through untouched.
func TestCoverDerivativeURL(t *testing.T) {
	const key = "https://cdn.example/abc123def4567890"
	cases := []struct {
		name, baseKey, size, want string
	}{
		{"bare key to detail", key, audio.CoverResolutionDetail, key + "/detail.jpg"},
		{"bare key to small", key, audio.CoverResolutionSmall, key + "/small.jpg"},
		{"original returns key", key, audio.CoverResolutionOriginal, key},
		{"empty size returns key", key, "", key},
		{"existing derivative swapped", key + "/medium.jpg", audio.CoverResolutionLarge, key + "/large.jpg"},
		{"webp derivative swapped", key + "/small.webp", audio.CoverResolutionMedium, key + "/medium.jpg"},
		{"foreign url passthrough", "https://other.example/cover.png", audio.CoverResolutionLarge, "https://other.example/cover.png"},
		{"local asset passthrough", "/covers/abc.jpg", audio.CoverResolutionSmall, "/covers/abc.jpg"},
		{"empty key", "", audio.CoverResolutionDetail, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := coverDerivativeURL(tc.baseKey, tc.size); got != tc.want {
				t.Errorf("coverDerivativeURL(%q, %q) = %q; want %q", tc.baseKey, tc.size, got, tc.want)
			}
		})
	}
}

// ── resolveSelectedImage ─────────────────────────────────────────────────

// TestResolveSelectedImagePersistedWins pins the persisted-URL contract:
// when the persisted cover_image_url matches a catalog image, THAT image
// is resolved (release artwork wins over book artwork). When it matches
// nothing, nil is returned so the caller fetches the persisted URL itself
// (a direct or foreign URL passes through) — never a different catalog
// image, which would capture a cover the operator did not select.
func TestResolveSelectedImagePersistedWins(t *testing.T) {
	book := &audiobookdb.Book{
		ID: "42",
		Images: []audiobookdb.Image{
			{ID: "b1", URL: "https://cdn.example/book-key", Width: 1000, Height: 1000},
		},
	}
	release := &audiobookdb.Release{
		ID: "5",
		Images: []audiobookdb.Image{
			{ID: "r1", URL: "https://cdn.example/release-key", Width: 800, Height: 800},
		},
	}

	// Persisted URL matches the release image → the release image wins.
	img := resolveSelectedImage(book, release, "https://cdn.example/release-key/medium.jpg")
	if img == nil || img.ID != "r1" {
		t.Fatalf("persisted release match: got %+v; want the release image", img)
	}

	// Persisted URL matches the book image → the book image is used.
	img = resolveSelectedImage(book, release, "https://cdn.example/book-key")
	if img == nil || img.ID != "b1" {
		t.Fatalf("persisted book match: got %+v; want the book image", img)
	}

	// Persisted URL matches NOTHING → nil (the caller fetches the
	// persisted URL itself), NOT a fallback to another catalog image.
	img = resolveSelectedImage(book, release, "https://foreign.example/sel.jpg")
	if img != nil {
		t.Fatalf("persisted no-match: got %+v; want nil so the persisted URL passes through", img)
	}
}

// TestResolveSelectedImageNoPersisted pins the fallback order when there is
// no persisted URL: the release's images win over the book's, and the
// largest image at most 1200px wide is preferred.
func TestResolveSelectedImageNoPersisted(t *testing.T) {
	book := &audiobookdb.Book{
		Images: []audiobookdb.Image{
			{ID: "b1", URL: "https://cdn.example/book-key", Width: 1000, Height: 1000},
		},
	}
	release := &audiobookdb.Release{
		Images: []audiobookdb.Image{
			{ID: "r1", URL: "https://cdn.example/release-key", Width: 500, Height: 500},
		},
	}
	if img := resolveSelectedImage(book, release, ""); img == nil || img.ID != "r1" {
		t.Fatalf("no persisted: got %+v; want the release image (release wins over book)", img)
	}

	// No release images: the book image is used.
	img := resolveSelectedImage(book, nil, "")
	if img == nil || img.ID != "b1" {
		t.Fatalf("no release: got %+v; want the book image", img)
	}

	// Largest-at-most-1200 preference: a 1500px image loses to a 1000px one.
	release2 := &audiobookdb.Release{
		Images: []audiobookdb.Image{
			{ID: "huge", URL: "https://cdn.example/huge", Width: 1500, Height: 1500},
			{ID: "mid", URL: "https://cdn.example/mid", Width: 1000, Height: 1000},
		},
	}
	if img := resolveSelectedImage(nil, release2, ""); img == nil || img.ID != "mid" {
		t.Fatalf("size preference: got %+v; want the 1000px image over the 1500px one", img)
	}
}

// ── storeCoverForBookResolved ────────────────────────────────────────────

// TestStoreCoverForBookResolvedDegrades pins the oversized/failed-original
// contract: when the original fetch fails, the capture degrades to the
// detail derivative so a book never goes coverless. The stubbed seams
// (lookupCoverHost + coverDialContext) make every fetch fail, and the log
// carries the degrade marker.
func TestStoreCoverForBookResolvedDegrades(t *testing.T) {
	oldLookup := lookupCoverHost
	lookupCoverHost = func(_ context.Context, host string) ([]string, error) {
		if strings.HasPrefix(host, "cdn.example") {
			return []string{"93.184.216.34"}, nil
		}
		return nil, net.UnknownNetworkError("no address")
	}
	t.Cleanup(func() { lookupCoverHost = oldLookup })
	oldDial := coverDialContext
	coverDialContext = func(_ context.Context, _ string, _ string) (net.Conn, error) {
		return nil, errRefused
	}
	t.Cleanup(func() { coverDialContext = oldDial })

	h := newTestHandler(t)
	h.svc.CoversDir = t.TempDir()
	h.svc.Processor = audio.NewProcessor("m4b-merge", h.svc.CoversDir, "", 1, "{author}/{title}", "info", "")
	h.svc.Processor.ApplyCoverResolution(audio.CoverResolutionOriginal)

	book := &audiobookdb.Book{
		ID: "42",
		Images: []audiobookdb.Image{
			{ID: "b1", URL: "https://cdn.example/book-key", Width: 1000, Height: 1000, SourceURL: "https://cdn.example/original.jpg"},
		},
	}

	logBuf := &strings.Builder{}
	log.SetOutput(logBuf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	snap := &BookSnapshot{BookID: 1}
	file, ok := h.storeCoverForBookResolved(context.Background(), 1, snap, book, nil, "")
	if ok || file != "" {
		t.Fatalf("store = (%q, %v); want (\"\", false) — every fetch fails", file, ok)
	}
	if !strings.Contains(logBuf.String(), "degrading to the detail derivative") {
		t.Errorf("the original failure did not degrade to the detail derivative; log: %s", logBuf.String())
	}
}

// errRefused is a fixed dial error for the degrade test.
var errRefused = errors.New("connection refused")

// ── NormalizeCoverResolution ─────────────────────────────────────────────

// TestNormalizeCoverResolution pins the vocabulary: empty maps to the
// documented default ("original"), each accepted value round-trips, and an
// unknown value is refused with a message naming the vocabulary.
func TestNormalizeCoverResolution(t *testing.T) {
	for _, v := range []string{"", "original", "detail", "large", "medium", "small", "  detail  "} {
		got, err := audio.NormalizeCoverResolution(v)
		if err != nil {
			t.Errorf("NormalizeCoverResolution(%q): unexpected error %v", v, err)
		}
		want := v
		if v == "" {
			want = audio.CoverResolutionOriginal
		}
		if v == "  detail  " {
			want = "detail"
		}
		if got != want {
			t.Errorf("NormalizeCoverResolution(%q) = %q; want %q", v, got, want)
		}
	}
	if _, err := audio.NormalizeCoverResolution("huge"); err == nil {
		t.Error("NormalizeCoverResolution(\"huge\"): want an error; got nil")
	} else if !strings.Contains(err.Error(), "original/detail/large/medium/small") {
		t.Errorf("error does not name the vocabulary: %v", err)
	}
}
