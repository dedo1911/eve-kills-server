package ingest

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/dedo1911/eve-kills-server/internal/killmail"
	"github.com/dedo1911/eve-kills-server/internal/stats"
	"github.com/dedo1911/eve-kills-server/internal/store"
)

func TestValueIndexer(t *testing.T) {
	dir := t.TempDir()
	s := newStore(t, dir)
	var kms []store.Killmail
	for i := int64(1); i <= 7; i++ {
		raw := json.RawMessage(fmt.Sprintf(`{"attackers":[{"character_id":7,"ship_type_id":587}],"killmail_id":%d,"killmail_time":"2026-11-%02dT10:00:00Z","solar_system_id":30000142,"victim":{"character_id":%d,"ship_type_id":587}}`, i, 10+i, 100+i))
		rec, _ := killmail.Build(raw, []byte(fmt.Sprintf(`{"hash":"h","totalValue":%d}`, i*1000)))
		info, _ := killmail.Inspect(rec)
		kms = append(kms, store.Killmail{ID: i, Day: info.Day, Record: rec})
	}
	if _, err := s.PutHistory(kms); err != nil {
		t.Fatal(err)
	}
	s.Close()
	// A database written before the value index existed has no state.
	db, err := pebble.Open(dir, &pebble.Options{Merger: stats.Merger})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Delete([]byte("m value-index"), pebble.Sync); err != nil {
		t.Fatal(err)
	}
	db.Close()
	s = newStore(t, dir)
	defer s.Close()
	if s.ValueIndexState().Done || s.ValueIndexCovers(20261101) {
		t.Fatal("done before the backfill")
	}
	reg := prometheus.NewRegistry()
	x := &ValueIndexer{Store: s, Log: quiet, Batch: 2, Metrics: NewMetrics(reg)}
	if err := x.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !s.ValueIndexState().Done || metric(t, reg, "evekills_value_index_complete") != 1 ||
		metric(t, reg, "evekills_value_index_backfill_killmails_total") != 7 ||
		metric(t, reg, "evekills_value_index_backfill_target_killmails") != 7 ||
		metric(t, reg, "evekills_value_index_backfill_day_timestamp_seconds") == 0 {
		t.Fatalf("not done: %+v", s.ValueIndexState())
	}
	if !s.ValueIndexCovers(0) {
		t.Fatal("done and not covering")
	}
}
