package r2z2

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/time/rate"
)

func server(t *testing.T) *httptest.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("/ephemeral/sequence.json", func(w http.ResponseWriter, r *http.Request) {
		if r.UserAgent() != "test/1" {
			t.Errorf("User-Agent %q", r.UserAgent())
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"sequence":100722011}`)
	})
	mux.HandleFunc("/ephemeral/5.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"killmail_id":9,"hash":"ab","esi":{"killmail_id":9},"zkb":{"hash":"ab","npc":true},"sequence_id":5,"uploaded_at":1795622350}`)
	})
	mux.HandleFunc("/ephemeral/6.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "30")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	mux.HandleFunc("/ephemeral/8.json", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	})
	mux.HandleFunc("/ephemeral/7.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, "<html>challenge</html>")
	})
	mux.HandleFunc("/history/totals.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"20071205":107,"20261124":12964}`)
	})
	mux.HandleFunc("/history/20261124.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"140130615":"a7ff","140130616":"1e47"}`)
	})
	mux.HandleFunc("/history/raw/20261124.json", func(w http.ResponseWriter, r *http.Request) {
		// Gzipped, as Cloudflare sends it to Go's default Accept-Encoding.
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip")
		gz := gzip.NewWriter(w)
		fmt.Fprint(gz, `{"140130615":{"killmail_id":140130615,"victim":{"items":[]}},"140130616":{"killmail_id":140130616}}`)
		gz.Close()
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestLimiter(t *testing.T) {
	srv := server(t)
	c := &Client{BaseURL: srv.URL, UserAgent: "test/1", Limiter: rate.NewLimiter(20, 1)}
	start := time.Now()
	for range 5 {
		if _, err := c.Sequence(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	// 20 a second, burst 1: the fifth request goes out 200 ms after the first.
	if took := time.Since(start); took < 190*time.Millisecond {
		t.Fatalf("5 requests in %v", took)
	}
}

func TestUrgentGoesFirst(t *testing.T) {
	srv := server(t)
	c := &Client{BaseURL: srv.URL, UserAgent: "test/1", Limiter: rate.NewLimiter(20, 1), UrgentGrace: 200 * time.Millisecond}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	// The history import and the backfill: requests as fast as allowed.
	var background atomic.Int64
	for range 2 {
		go func() {
			for ctx.Err() == nil {
				if _, err := c.Sequence(ctx); err == nil {
					background.Add(1)
				}
			}
		}()
	}
	time.Sleep(200 * time.Millisecond)

	// The live feed catching up: ten requests take the whole budget.
	before := background.Load()
	start := time.Now()
	live := Urgent(context.Background())
	for range 10 {
		if _, err := c.Sequence(live); err != nil {
			t.Fatal(err)
		}
	}
	took := time.Since(start)
	during := background.Load() - before
	if took > 700*time.Millisecond || during > 2 {
		t.Fatalf("10 urgent requests took %v, %d background ones went between", took, during)
	}
	// After the grace the others go on.
	time.Sleep(600 * time.Millisecond)
	if background.Load()-before-during < 3 {
		t.Fatal("background requests did not resume")
	}
}

func TestBlockFor(t *testing.T) {
	srv := server(t)
	c := &Client{BaseURL: srv.URL, UserAgent: "test/1", BlockFor: 100 * time.Millisecond}
	// 403 without Retry-After: the client holds requests for BlockFor.
	if _, err := c.Ephemeral(context.Background(), 8); err == nil {
		t.Fatal("no error on 403")
	}
	start := time.Now()
	if _, err := c.Sequence(context.Background()); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took < 90*time.Millisecond {
		t.Fatalf("not held after a 403: %v", took)
	}
}

func TestClient(t *testing.T) {
	srv := server(t)
	var kinds []string
	c := &Client{BaseURL: srv.URL, UserAgent: "test/1"}
	c.Observe = func(kind string, status int, _ time.Duration) {
		kinds = append(kinds, fmt.Sprintf("%s:%d", kind, status))
	}
	ctx := context.Background()

	if seq, err := c.Sequence(ctx); err != nil || seq != 100722011 {
		t.Fatalf("Sequence: %d %v", seq, err)
	}
	e, err := c.Ephemeral(ctx, 5)
	if err != nil || e.KillmailID != 9 || e.SequenceID != 5 || string(e.ZKB) != `{"hash":"ab","npc":true}` || string(e.ESI) != `{"killmail_id":9}` {
		t.Fatalf("Ephemeral: %+v %v", e, err)
	}
	if _, err := c.Ephemeral(ctx, 4); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing file: %v", err)
	}
	var se *StatusError
	if _, err := c.Ephemeral(ctx, 6); !errors.As(err, &se) || se.Status != 429 || se.RetryAfter.Seconds() != 30 {
		t.Fatalf("429: %v", err)
	}
	// Every request now waits out the Retry-After.
	if until := time.Until(c.BlockedUntil()); until < 29*time.Second || until > 30*time.Second {
		t.Fatalf("blocked for %v", until)
	}
	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	if _, err := c.Sequence(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("request while blocked: %v", err)
	}
	cancel()
	c.mu.Lock()
	c.blockedUntil = time.Time{}
	c.mu.Unlock()
	if _, err := c.Ephemeral(ctx, 7); err == nil || !strings.Contains(err.Error(), "content type") {
		t.Fatalf("HTML answer: %v", err)
	}
	totals, err := c.Totals(ctx)
	if err != nil || len(totals) != 2 || totals[20261124] != 12964 {
		t.Fatalf("Totals: %v %v", totals, err)
	}
	hashes, err := c.Hashes(ctx, 20261124)
	if err != nil || hashes[140130616] != "1e47" {
		t.Fatalf("Hashes: %v %v", hashes, err)
	}
	got := map[int64]string{}
	err = c.Raw(ctx, 20261124, func(id int64, esi json.RawMessage) error {
		got[id] = string(esi)
		return nil
	})
	if err != nil || got[140130615] != `{"killmail_id":140130615,"victim":{"items":[]}}` || got[140130616] != `{"killmail_id":140130616}` {
		t.Fatalf("Raw: %v %v", got, err)
	}
	if err := c.Raw(ctx, 20261123, func(int64, json.RawMessage) error { return nil }); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing day: %v", err)
	}
	want := "[sequence:200 ephemeral:200 ephemeral:404 ephemeral:429 ephemeral:200 totals:200 hashes:200 raw:200 raw:404]"
	if fmt.Sprint(kinds) != want {
		t.Fatalf("observed %v", kinds)
	}
}
