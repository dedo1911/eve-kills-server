package wk

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/dedo1911/eve-kills-server/internal/store"
)

// Server answers wanderer-kills' routes.
type Server struct {
	Hub     *Hub
	Store   *store.Store
	Shaper  *Shaper
	Log     *slog.Logger
	Metrics *Metrics
	// Ping is the idle time after which the SSE stream writes a comment
	// line; wanderer-kills wrote one after 10 s.
	Ping time.Duration
	// LookupTimeout bounds the name lookups of GET /api/v1/killmail/{id}.
	LookupTimeout time.Duration
	// PreloadPerSystem is how many killmails of the last day a channel
	// gets per system on join; wanderer-kills sent 5.
	PreloadPerSystem int

	mux *http.ServeMux
}

// Handler returns the routes.
func (s *Server) Handler() http.Handler {
	if s.Ping <= 0 {
		s.Ping = 10 * time.Second
	}
	if s.LookupTimeout <= 0 {
		s.LookupTimeout = 3 * time.Second
	}
	if s.PreloadPerSystem <= 0 {
		s.PreloadPerSystem = 5
	}
	if s.Metrics == nil {
		s.Metrics = NewMetrics(nil)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/kills/stream", s.stream)
	mux.HandleFunc("GET /api/v1/killmail/{id}", s.killmail)
	mux.HandleFunc("GET /socket/websocket", s.socket)
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "timestamp": now()})
	})
	mux.HandleFunc("GET /{$}", s.help)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeErr(w, http.StatusNotFound, "Not found", "NOT_FOUND")
	})
	return mux
}

// now is wanderer-kills' timestamp: ISO 8601 UTC with microseconds.
func now() string { return time.Now().UTC().Format("2006-01-02T15:04:05.000000Z") }

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg, errCode string) {
	writeJSON(w, code, map[string]any{"error": msg, "code": errCode, "details": nil, "timestamp": now()})
}

// killmail answers one killmail as {"data": killmail, "timestamp": ...}, or
// 404. capsuleers-killfeed asks it for the killmails its audit finds
// missing.
func (s *Server) killmail(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, http.StatusBadRequest, "Invalid killmail ID", "INVALID_ID")
		return
	}
	rec, _, ok, err := s.Store.Get(id)
	if err != nil {
		s.Log.Error("compat: killmail", "killmail_id", id, "err", err)
		writeErr(w, http.StatusInternalServerError, "Internal error", "INTERNAL_ERROR")
		return
	}
	if !ok {
		s.Metrics.lookups.WithLabelValues("not_found").Inc()
		writeErr(w, http.StatusNotFound, "Killmail not found", "NOT_FOUND")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), s.LookupTimeout)
	shaped := s.Shaper.Shape(ctx, [][]byte{rec})
	cancel()
	if len(shaped) == 0 {
		writeErr(w, http.StatusInternalServerError, "Internal error", "INTERNAL_ERROR")
		return
	}
	s.Metrics.lookups.WithLabelValues("found").Inc()
	writeJSON(w, http.StatusOK, map[string]any{"data": json.RawMessage(shaped[0].JSON), "timestamp": now()})
}

// stream is wanderer-kills' SSE stream: retry: 2000, then one "data:" line
// per killmail of the live feed, a ": ping" comment after Ping without
// output. system_ids picks systems; without it the stream has every one.
func (s *Server) stream(w http.ResponseWriter, r *http.Request) {
	var systems map[int64]bool
	if v := r.URL.Query().Get("system_ids"); v != "" {
		systems = map[int64]bool{}
		for _, part := range strings.Split(v, ",") {
			id, err := strconv.ParseInt(strings.TrimSpace(part), 10, 64)
			if err != nil || id <= 0 || len(systems) >= 100 {
				writeErr(w, http.StatusBadRequest, "Invalid system_ids", "INVALID_PARAMETERS")
				return
			}
			systems[id] = true
		}
	}
	rc := http.NewResponseController(w)
	// The API server's write timeout would cut the stream.
	rc.SetWriteDeadline(time.Time{})
	h := w.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write([]byte("retry: 2000\n\n")); err != nil {
		return
	}
	rc.Flush()

	var filter func(*Shaped) bool
	if systems != nil {
		filter = func(k *Shaped) bool { return systems[k.SystemID] }
	}
	sub := s.Hub.Subscribe(filter)
	defer s.Hub.Unsubscribe(sub)
	s.Metrics.connections.WithLabelValues("sse").Inc()
	defer s.Metrics.connections.WithLabelValues("sse").Dec()

	ping := time.NewTimer(s.Ping)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-sub.Done():
			return
		case <-ping.C:
			if _, err := w.Write([]byte(": ping\n\n")); err != nil {
				return
			}
			rc.Flush()
		case k := <-sub.C:
			buf := make([]byte, 0, len(k.JSON)+8)
			buf = append(buf, "data: "...)
			buf = append(buf, k.JSON...)
			buf = append(buf, "\n\n"...)
			if _, err := w.Write(buf); err != nil {
				return
			}
			rc.Flush()
			s.Metrics.pushed.WithLabelValues("sse").Inc()
		}
		ping.Reset(s.Ping)
	}
}
