package zkbprices

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseAndEncode(t *testing.T) {
	doc, err := Parse([]byte(`{"typeID":34,"2007-12-06":"3.8","2007-12-05":3.7,"2007-12-07":0,"currentPrice":4.08}`))
	if err != nil {
		t.Fatal(err)
	}
	if doc.Current != 4.08 || len(doc.Series.Days) != 3 || doc.Series.Prices[0] != 3.7 || doc.Series.Prices[1] != 3.8 || doc.Series.Prices[2] != 0 {
		t.Fatalf("parsed: %+v", doc)
	}
	if doc.Series.Days[1]-doc.Series.Days[0] != 1 {
		t.Fatalf("days: %v", doc.Series.Days)
	}
	doc.FetchedAt = time.Unix(1795000000, 0)
	back, err := Decode(Encode(doc))
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(back) != fmt.Sprint(doc) {
		t.Fatalf("round trip:\n%+v\n%+v", back, doc)
	}
	if _, err := Decode([]byte{9, 1, 2}); err == nil {
		t.Fatal("bad encoding accepted")
	}
	empty, err := Parse([]byte(`{"currentPrice":0.01}`))
	if err != nil || empty.Current != 0.01 || len(empty.Series.Days) != 0 {
		t.Fatalf("empty: %+v %v", empty, err)
	}
}

func TestFetchHoldsAfter429(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("User-Agent") != "test-agent" {
			t.Errorf("User-Agent %q", r.Header.Get("User-Agent"))
		}
		switch r.URL.Path {
		case "/api/prices/34/":
			fmt.Fprint(w, `{"typeID":34,"2026-11-25":4,"currentPrice":4}`)
		case "/api/prices/35/":
			w.Header().Set("Retry-After", "120")
			w.WriteHeader(http.StatusTooManyRequests)
		default:
			t.Errorf("path %s", r.URL.Path)
		}
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), UserAgent: "test-agent", BlockFor: time.Minute}
	doc, err := c.Fetch(context.Background(), 34)
	if err != nil || len(doc.Series.Days) != 1 || doc.FetchedAt.IsZero() {
		t.Fatalf("fetch: %+v %v", doc, err)
	}
	if _, err := c.Fetch(context.Background(), 35); !errors.Is(err, ErrBlocked) {
		t.Fatalf("429: %v", err)
	}
	if until := time.Until(c.BlockedUntil()); until < 100*time.Second {
		t.Fatalf("held for %v, want Retry-After", until)
	}
	// Held: no request goes out.
	if _, err := c.Fetch(context.Background(), 34); !errors.Is(err, ErrBlocked) || calls.Load() != 2 {
		t.Fatalf("while held: %v, %d calls", err, calls.Load())
	}
}
