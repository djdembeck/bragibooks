package audnexus

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestGetBookDecodes200(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/books/B0DNRN1H54" {
			t.Errorf("path = %q; want /books/B0DNRN1H54", r.URL.Path)
		}
		if got := r.URL.Query().Get("region"); got != "jp" {
			t.Errorf("region = %q; want jp", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(Book{ASIN: "B0DNRN1H54", Title: "Test", Region: "jp"})
	}))
	defer srv.Close()

	c := NewClient(srv.URL)
	book, err := c.GetBook(context.Background(), "B0DNRN1H54", "jp")
	if err != nil {
		t.Fatalf("GetBook: %v", err)
	}
	if book.ASIN != "B0DNRN1H54" || book.Region != "jp" {
		t.Errorf("book = %+v; want B0DNRN1H54/jp", book)
	}
}

func TestGetBookMapsRegionUnavailable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error": map[string]any{"code": "REGION_UNAVAILABLE", "message": "not in this region"},
		})
	}))
	defer srv.Close()

	c := NewClient(srv.URL)
	_, err := c.GetBook(context.Background(), "B0DNRN1H54", "jp")
	if !errors.Is(err, ErrRegionUnavailable) {
		t.Fatalf("err = %v; want ErrRegionUnavailable", err)
	}
}

func TestGetBookMapsProductDelisted(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error": map[string]any{"code": "PRODUCT_DELISTED", "message": "delisted"},
		})
	}))
	defer srv.Close()

	c := NewClient(srv.URL)
	_, err := c.GetBook(context.Background(), "B0DNRN1H54", "us")
	if !errors.Is(err, ErrProductDelisted) {
		t.Fatalf("err = %v; want ErrProductDelisted", err)
	}
}

func TestSearchDecodesArray(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/books/search" {
			t.Errorf("path = %q; want /books/search", r.URL.Path)
		}
		if got := r.URL.Query().Get("q"); got != "Test Book" {
			t.Errorf("q = %q; want Test Book", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]SearchResult{
			{ASIN: "B0USCOUNTER", Title: "Test Book", Authors: []Author{{Name: "Author"}}, Region: "us"},
		})
	}))
	defer srv.Close()

	c := NewClient(srv.URL)
	results, err := c.Search(context.Background(), "Test Book", "us")
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(results) != 1 || results[0].ASIN != "B0USCOUNTER" {
		t.Errorf("results = %+v; want one B0USCOUNTER", results)
	}
}

func TestStalledRequestHitsDeadline(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	defer close(release)

	c := NewClient(srv.URL)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := c.GetBook(ctx, "B0DNRN1H54", "us")
	if err == nil {
		t.Fatal("expected a deadline error, got nil")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("deadline did not fire promptly: elapsed %v", elapsed)
	}
}

func TestRedirectRefused(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer srv.Close()

	c := NewClient(srv.URL)
	_, err := c.GetBook(context.Background(), "B0DNRN1H54", "us")
	if err == nil {
		t.Fatal("expected a redirect error, got nil")
	}
}
