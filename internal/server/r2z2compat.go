package server

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"github.com/dedo1911/eve-kills-server/internal/killmail"
)

// ephemeralFile is one file of R2Z2's live feed, as zKillboard serves it.
type ephemeralFile struct {
	KillmailID int64           `json:"killmail_id"`
	Hash       string          `json:"hash"`
	ESI        json.RawMessage `json:"esi"`
	ZKB        json.RawMessage `json:"zkb"`
	SequenceID int64           `json:"sequence_id"`
	UploadedAt int64           `json:"uploaded_at"`
}

// ephemeral answers /ephemeral/sequence.json and /ephemeral/{N}.json the
// way r2z2.zkillboard.com does, from the feed stored here, so a client of
// R2Z2 (zkillbot) moves over by changing its base URL. Unlike R2Z2, files
// do not expire and there is no per-IP limit; a 404 still means "not
// published yet".
func (s *Server) ephemeral(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("file")
	if name == "sequence.json" {
		seq, _ := s.store.LastSequence()
		if seq == 0 {
			writeError(w, http.StatusNotFound, "no sequence stored yet")
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, map[string]int64{"sequence": seq})
		return
	}
	num, ok := strings.CutSuffix(name, ".json")
	seq, err := strconv.ParseInt(num, 10, 64)
	if !ok || err != nil || seq <= 0 || strconv.FormatInt(seq, 10) != num {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	e, found, err := s.store.FeedEntry(seq)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if !found {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	rec, _, found, err := s.store.Get(e.ID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if !found {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	esi, zkb, err := killmail.Split(rec)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	var z struct {
		Hash string `json:"hash"`
	}
	json.Unmarshal(zkb, &z)
	s.metrics.killmails.Add(1)
	w.Header().Set("Cache-Control", "public, max-age=60")
	writeJSON(w, http.StatusOK, ephemeralFile{
		KillmailID: e.ID, Hash: z.Hash, ESI: esi, ZKB: zkb,
		SequenceID: e.Sequence, UploadedAt: e.UploadedAt,
	})
}
