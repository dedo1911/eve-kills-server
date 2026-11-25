package names

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dedo1911/eve-kills-server/internal/store"
)

// fakeESI knows IDs 1..999 as characters and 1000.. as corporations, and
// refuses a batch containing 666, as ESI refuses a batch with one bad ID.
func fakeESI(t *testing.T, remain *atomic.Int64, calls *atomic.Int64) *httptest.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /universe/names", func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("X-Compatibility-Date") == "" {
			t.Error("no compatibility date")
		}
		var ids []int64
		json.NewDecoder(r.Body).Decode(&ids)
		w.Header().Set("X-Esi-Error-Limit-Reset", "30")
		for _, id := range ids {
			if id == 666 {
				w.Header().Set("X-Esi-Error-Limit-Remain", fmt.Sprint(remain.Add(-1)))
				http.Error(w, `{"error":"Ensure all IDs are valid before resolving"}`, http.StatusNotFound)
				return
			}
		}
		w.Header().Set("X-Esi-Error-Limit-Remain", fmt.Sprint(remain.Load()))
		var out []map[string]any
		for _, id := range ids {
			cat := "character"
			if id >= 1000 {
				cat = "corporation"
			}
			out = append(out, map[string]any{"id": id, "name": fmt.Sprintf("name%d", id), "category": cat})
		}
		json.NewEncoder(w).Encode(out)
	})
	mux.HandleFunc("GET /corporations/{id}", func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		fmt.Fprintf(w, `{"name":"name%s","ticker":"T%s"}`, r.PathValue("id"), r.PathValue("id"))
	})
	mux.HandleFunc("POST /v1/tables/types/batch", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Keys []int64 `json:"keys"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		out := map[string]any{}
		for _, k := range body.Keys {
			if k != 9 {
				out[fmt.Sprint(k)] = map[string]any{"typeID": k, "name": fmt.Sprintf("type%d", k)}
			}
		}
		json.NewEncoder(w).Encode(out)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func newResolver(t *testing.T, url string) *Resolver {
	st, err := store.Open(t.TempDir(), store.Options{CacheBytes: 8 << 20})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return &Resolver{Store: st, ESI: url, SDE: url, UserAgent: "test", Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
}

func TestEntities(t *testing.T) {
	var remain, calls atomic.Int64
	remain.Store(100)
	srv := fakeESI(t, &remain, &calls)
	r := newResolver(t, srv.URL)
	ctx := context.Background()
	got := r.Entities(ctx, []int64{1, 2, 666, 1001, 2, 0})
	if len(got) != 3 || got[1].Name != "name1" || got[1001].Category != "corporation" {
		t.Fatalf("got %v", got)
	}
	if _, ok := got[666]; ok {
		t.Fatal("a refused ID has a name")
	}
	// One refused batch of 4 costs a few split requests, not one per ID.
	if c := calls.Load(); c > 6 {
		t.Fatalf("%d requests", c)
	}
	// Cached now, the refusal included.
	calls.Store(0)
	got = r.Entities(ctx, []int64{1, 2, 666, 1001})
	if len(got) != 3 || calls.Load() != 0 {
		t.Fatalf("second lookup: %v, %d requests", got, calls.Load())
	}
}

func TestEntitiesSurviveRestart(t *testing.T) {
	var remain, calls atomic.Int64
	remain.Store(100)
	srv := fakeESI(t, &remain, &calls)
	r := newResolver(t, srv.URL)
	r.Entities(context.Background(), []int64{5})
	// A new resolver on the same store: no request.
	r2 := &Resolver{Store: r.Store, ESI: srv.URL, UserAgent: "test"}
	calls.Store(0)
	if got := r2.Entities(context.Background(), []int64{5}); got[5].Name != "name5" || calls.Load() != 0 {
		t.Fatalf("got %v, %d requests", got, calls.Load())
	}
}

func TestBudgetHold(t *testing.T) {
	var remain, calls atomic.Int64
	remain.Store(51)
	srv := fakeESI(t, &remain, &calls)
	r := newResolver(t, srv.URL)
	// The refusal takes the budget to 50, the floor: nothing more is asked.
	r.Entities(context.Background(), []int64{666})
	calls.Store(0)
	if got := r.Entities(context.Background(), []int64{7}); len(got) != 0 || calls.Load() != 0 {
		t.Fatalf("asked ESI below the floor: %v, %d requests", got, calls.Load())
	}
}

func TestTickers(t *testing.T) {
	var remain, calls atomic.Int64
	remain.Store(100)
	srv := fakeESI(t, &remain, &calls)
	r := newResolver(t, srv.URL)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.RunTickers(ctx)
	for !r.tickerOn.Load() {
		time.Sleep(time.Millisecond)
	}
	r.Entities(ctx, []int64{1001, 3})
	deadline := time.Now().Add(5 * time.Second)
	for {
		if got := r.Entities(ctx, []int64{1001}); got[1001].Ticker == "T1001" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("ticker not fetched")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestTypes(t *testing.T) {
	var remain, calls atomic.Int64
	srv := fakeESI(t, &remain, &calls)
	r := newResolver(t, srv.URL)
	got := r.Types(context.Background(), []int64{587, 9, 587})
	if len(got) != 1 || !strings.HasPrefix(got[587], "type587") {
		t.Fatalf("got %v", got)
	}
}
