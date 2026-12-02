// Package store keeps the killmails in a Pebble database: an LSM tree whose
// sstables are cut into 64 KiB blocks and compressed with zstd. Killmails of
// the same hour sit next to each other under their ID and share most of
// their JSON, so a block compresses about eight times; the archive takes a
// quarter of the space Postgres needs for the same rows (see README).
//
// Keys:
//
//	k <id:8>            the record: header (format, source) + JSON
//	d <day:4> <id:8>    day index, empty value
//	s <seq:8>           R2Z2 feed: <id:8> <uploaded_at:8>
//	c <day:4>           killmails stored for the day: <count:8>
//	h <day:4>           history import state of the day, JSON
//	m r2z2-next         next R2Z2 sequence to fetch: <seq:8>
//	m r2z2-backfill     backfill of the feed published before the first start: <next:8> <end:8>
//	m history-synced    last finished pass of the history import: <unix:8>
//	n <id:8>            name cache of the compatibility layer, JSON
//	i ...               who was on each killmail, see index.go
//	m index             how far the index backfill has got
//	g ...               the solar system and ship types of each killmail, see search.go
//	m search-index      how far the search index backfill has got
//	p, v, m values      computed values of archived killmails, see values.go
//	q, a, m prices      the price of every item line of a killmail, see prices.go
//	t, r, u, y          statistics per character, corporation and alliance (package stats)
//	x, m stats          which killmails the statistics count, see stats.go
//	j, l, o, L          Pilot Intel per character, the last 92 days (package intel)
//	z, m intel          which killmails Pilot Intel counts, see intel.go
//	b, f                monthly statistics and ship types killed (package stats)
//	e, m monthly        which killmails the monthly statistics count, see monthly.go
//	H                   activity per UTC hour of the last 92 days (package stats)
//	G, m activity       which killmails the activity counts, see activity.go
//	V, W, m value-index the killmails by value, see valueindex.go
//
// Integers are big-endian, so keys sort by number. One process owns the
// directory; writers are serialized inside it.
package store

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/bloom"
	"github.com/cockroachdb/pebble/v2/sstable"

	"github.com/dedo1911/eve-kills-server/internal/killmail"
	"github.com/dedo1911/eve-kills-server/internal/stats"
)

// Source says where the stored copy of a killmail came from.
type Source byte

const (
	// SourceHistory is a killmail from R2Z2's daily archive: the ESI
	// killmail and its hash, without zKillboard's values and labels.
	SourceHistory Source = 1
	// SourceLive is a killmail from the R2Z2 live feed, with the zkb
	// object zKillboard published.
	SourceLive Source = 2
)

func (s Source) String() string {
	switch s {
	case SourceHistory:
		return "history"
	case SourceLive:
		return "live"
	}
	return "unknown"
}

// formatJSON is the first byte of every stored record: the rest is the
// record's JSON. A new layout gets a new number, so old rows stay readable.
const formatJSON = 1

const (
	prefixKillmail = 'k'
	prefixDay      = 'd'
	prefixFeed     = 's'
	prefixCount    = 'c'
	prefixDayState = 'h'
)

var (
	keyCursor        = []byte("m r2z2-next")
	keyBackfill      = []byte("m r2z2-backfill")
	keyHistorySynced = []byte("m history-synced")
)

// Killmail is a record ready to store.
type Killmail struct {
	ID     int64
	Day    killmail.Day
	Record []byte // killmail.Build output
}

// DayState records the import of one day of R2Z2's history archive.
type DayState struct {
	// ZkillTotal is the count totals.json gave for the day when it was
	// imported. The day is imported again when that count changes.
	ZkillTotal int `json:"zkill_total"`
	// Archived is how many killmails the raw file held.
	Archived int `json:"archived"`
	// Inserted is how many of them were new to the store.
	Inserted int `json:"inserted"`
	// Missing is set when R2Z2 had no raw file for the day.
	Missing    bool      `json:"missing,omitempty"`
	ImportedAt time.Time `json:"imported_at"`
}

// Options tunes the database.
type Options struct {
	// CacheBytes is the block cache, holding uncompressed blocks.
	CacheBytes int64
	Logger     *slog.Logger
}

// Store is the killmail database.
type Store struct {
	db  *pebble.DB
	log *slog.Logger

	// mu serializes writers: the live feed and the history import both
	// check whether a killmail exists before writing it, and keep the
	// day counters.
	mu sync.Mutex

	countsMu sync.RWMutex
	counts   map[killmail.Day]int64
	total    atomic.Int64

	lastSeq      atomic.Int64
	lastUploaded atomic.Int64

	changedMu sync.Mutex
	changed   chan struct{}

	indexDone  atomic.Bool
	searchDone atomic.Bool

	statsDone  atomic.Bool
	statsAfter atomic.Int64

	monthlyDone  atomic.Bool
	monthlyAfter atomic.Int64

	intelDone   atomic.Bool
	intelDay    atomic.Uint32
	intelAfter  atomic.Int64
	intelStored atomic.Int64

	activityDone   atomic.Bool
	activityDay    atomic.Uint32
	activityAfter  atomic.Int64
	activityStored atomic.Int64

	valueDone  atomic.Bool
	valueDay   atomic.Uint32
	valueAfter atomic.Int64

	// pricesMarked counts the killmails waiting for their prices (a keys).
	pricesMarked atomic.Int64
}

// Open opens or creates the database in dir.
func Open(dir string, o Options) (*Store, error) {
	if o.CacheBytes <= 0 {
		o.CacheBytes = 256 << 20
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	cache := pebble.NewCache(o.CacheBytes)
	defer cache.Unref()
	opts := &pebble.Options{
		FormatMajorVersion: pebble.FormatNewest,
		Cache:              cache,
		MemTableSize:       64 << 20,
		Merger:             stats.Merger,
		Logger:             pebbleLogger{o.Logger},
	}
	for i := range opts.Levels {
		l := &opts.Levels[i]
		l.BlockSize = 64 << 10
		l.IndexBlockSize = 256 << 10
		l.FilterPolicy = bloom.FilterPolicy(10)
		l.FilterType = pebble.TableFilter
	}
	opts.ApplyCompressionSettings(func() pebble.DBCompressionSettings {
		return pebble.UniformDBCompressionSettings(sstable.ZstdCompression)
	})
	db, err := pebble.Open(dir, opts)
	if err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	s := &Store{db: db, log: o.Logger, counts: map[killmail.Day]int64{}, changed: make(chan struct{})}
	if err := s.load(); err != nil {
		db.Close()
		return nil, err
	}
	if err := s.openIndex(); err != nil {
		db.Close()
		return nil, err
	}
	if err := s.openSearchIndex(); err != nil {
		db.Close()
		return nil, err
	}
	if err := s.openValues(); err != nil {
		db.Close()
		return nil, err
	}
	if err := s.openStats(); err != nil {
		db.Close()
		return nil, err
	}
	if err := s.openPrices(); err != nil {
		db.Close()
		return nil, err
	}
	if err := s.openIntel(); err != nil {
		db.Close()
		return nil, err
	}
	if err := s.openMonthly(); err != nil {
		db.Close()
		return nil, err
	}
	if err := s.openActivity(); err != nil {
		db.Close()
		return nil, err
	}
	if err := s.openValueIndex(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// load reads the day counters and the newest feed entry.
func (s *Store) load() error {
	it, err := s.db.NewIter(prefixBounds([]byte{prefixCount}))
	if err != nil {
		return err
	}
	var total int64
	for it.First(); it.Valid(); it.Next() {
		k, v := it.Key(), it.Value()
		if len(k) != 5 || len(v) != 8 {
			continue
		}
		n := int64(binary.BigEndian.Uint64(v))
		s.counts[killmail.Day(binary.BigEndian.Uint32(k[1:]))] = n
		total += n
	}
	if err := it.Close(); err != nil {
		return err
	}
	s.total.Store(total)

	it, err = s.db.NewIter(prefixBounds([]byte{prefixFeed}))
	if err != nil {
		return err
	}
	if it.Last() && len(it.Key()) == 9 && len(it.Value()) == 16 {
		s.lastSeq.Store(int64(binary.BigEndian.Uint64(it.Key()[1:])))
		s.lastUploaded.Store(int64(binary.BigEndian.Uint64(it.Value()[8:])))
	}
	return it.Close()
}

// Close flushes and closes the database.
func (s *Store) Close() error { return s.db.Close() }

// Get returns a copy of the record of a killmail and where it came from.
// ok is false when the killmail is not stored.
func (s *Store) Get(id int64) (rec []byte, src Source, ok bool, err error) {
	v, closer, err := s.db.Get(killmailKey(id))
	if errors.Is(err, pebble.ErrNotFound) {
		return nil, 0, false, nil
	}
	if err != nil {
		return nil, 0, false, err
	}
	defer closer.Close()
	rec, src, err = decodeRecord(v)
	if err != nil {
		return nil, 0, false, fmt.Errorf("killmail %d: %w", id, err)
	}
	return append([]byte(nil), rec...), src, true, nil
}

func (s *Store) exists(id int64) (bool, error) {
	_, closer, err := s.db.Get(killmailKey(id))
	if errors.Is(err, pebble.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	closer.Close()
	return true, nil
}

// PutLive stores a killmail from the R2Z2 feed, replacing any stored copy:
// the feed carries zKillboard's values, and a killmail it sends again was
// reprocessed. The feed entry and the cursor (next, the sequence to fetch
// after this one) are written in the same batch, so a crash never leaves a
// killmail stored without the cursor past it, or the other way round.
// inserted is false when the killmail was already stored.
func (s *Store) PutLive(km Killmail, seq, uploadedAt, next int64) (inserted bool, err error) {
	inserted, _, err = s.putFeed(km, seq, uploadedAt, keyCursor, u64(uint64(next)), false)
	return inserted, err
}

// PutBackfill stores a killmail read from the part of the R2Z2 feed that
// was already published when the live feed first started (see
// SetBackfill), with the backfill cursor. A copy the live feed stored is
// newer and stays; a copy from the archive is replaced, since it lacks
// zKillboard's values. replaced is false when the stored copy stayed.
func (s *Store) PutBackfill(km Killmail, seq, uploadedAt, next, end int64) (replaced bool, err error) {
	_, replaced, err = s.putFeed(km, seq, uploadedAt, keyBackfill, backfillValue(next, end), true)
	return replaced, err
}

func (s *Store) putFeed(km Killmail, seq, uploadedAt int64, cursorKey, cursor []byte, keepLive bool) (inserted, written bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	old, src, known, err := s.current(km.ID)
	if err != nil {
		return false, false, err
	}
	written = !(keepLive && known && src == SourceLive)
	b := s.db.NewBatch()
	defer b.Close()
	iw := s.newIntelWriter(b)
	var marked, activityCounted int64
	if written {
		b.Set(killmailKey(km.ID), encodeRecord(SourceLive, km.Record), nil)
		b.Set(dayKey(km.Day, km.ID), nil, nil)
		s.index(b, km)
		// Its prices are computed apart (ingest.Valuer): the feed does not
		// wait on zKillboard.
		if marked, err = s.markForPrices(b, km.ID); err != nil {
			return false, false, err
		}
		if known {
			if err := s.statsReplace(b, km.ID, old, km.Record); err != nil {
				return false, false, err
			}
			if err := s.monthlyReplace(b, km.ID, old, km.Record); err != nil {
				return false, false, err
			}
			if err := iw.replace(km.ID, old, km.Record); err != nil {
				return false, false, err
			}
			if err := s.activityReplace(b, km.ID, old, km.Record); err != nil {
				return false, false, err
			}
			s.valueReplace(b, km.ID, old, km.Record)
		} else {
			s.valueNew(b, km.ID, km.Record)
			s.statsNew(b, km.ID, km.Record)
			s.monthlyNew(b, km.ID, km.Record)
			activityCounted += s.activityNew(b, km)
			if err := iw.add(km.ID, km.Record); err != nil {
				return false, false, err
			}
		}
	}
	var feed [16]byte
	binary.BigEndian.PutUint64(feed[:8], uint64(km.ID))
	binary.BigEndian.PutUint64(feed[8:], uint64(uploadedAt))
	b.Set(feedKey(seq), feed[:], nil)
	b.Set(cursorKey, cursor, nil)
	delta := map[killmail.Day]int64{}
	if !known {
		delta[km.Day] = 1
		s.setCounts(b, delta)
	}
	if err := b.Commit(pebble.Sync); err != nil {
		return false, false, err
	}
	s.applyCounts(delta)
	s.intelStored.Add(iw.counted)
	s.activityStored.Add(activityCounted)
	s.pricesMarked.Add(marked)
	if seq > s.lastSeq.Load() {
		s.lastSeq.Store(seq)
		s.lastUploaded.Store(uploadedAt)
	}
	s.notify()
	return !known, written, nil
}

// source returns where the stored copy of a killmail came from.
func (s *Store) source(id int64) (Source, bool, error) {
	v, closer, err := s.db.Get(killmailKey(id))
	if errors.Is(err, pebble.ErrNotFound) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	defer closer.Close()
	_, src, err := decodeRecord(v)
	if err != nil {
		return 0, false, fmt.Errorf("killmail %d: %w", id, err)
	}
	return src, true, nil
}

// Backfill returns the backfill range: the sequences from next to end
// (excluded) that R2Z2 had already published when the live feed first
// started at end. next is 0 until the oldest of them is known. ok is
// false when no backfill was ever set.
func (s *Store) Backfill() (next, end int64, ok bool, err error) {
	v, closer, err := s.db.Get(keyBackfill)
	if errors.Is(err, pebble.ErrNotFound) {
		return 0, 0, false, nil
	}
	if err != nil {
		return 0, 0, false, err
	}
	defer closer.Close()
	if len(v) != 16 {
		return 0, 0, false, errors.New("store: bad backfill cursor")
	}
	return int64(binary.BigEndian.Uint64(v[:8])), int64(binary.BigEndian.Uint64(v[8:])), true, nil
}

// SetBackfill moves the backfill cursor without storing a killmail.
func (s *Store) SetBackfill(next, end int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.db.Set(keyBackfill, backfillValue(next, end), pebble.Sync)
}

func backfillValue(next, end int64) []byte {
	v := make([]byte, 16)
	binary.BigEndian.PutUint64(v[:8], uint64(next))
	binary.BigEndian.PutUint64(v[8:], uint64(end))
	return v
}

// FeedEntry returns the feed entry of a sequence, without its record.
func (s *Store) FeedEntry(seq int64) (e FeedEntry, ok bool, err error) {
	v, closer, err := s.db.Get(feedKey(seq))
	if errors.Is(err, pebble.ErrNotFound) {
		return FeedEntry{}, false, nil
	}
	if err != nil {
		return FeedEntry{}, false, err
	}
	defer closer.Close()
	if len(v) != 16 {
		return FeedEntry{}, false, errors.New("store: bad feed entry")
	}
	return FeedEntry{
		Sequence:   seq,
		ID:         int64(binary.BigEndian.Uint64(v[:8])),
		UploadedAt: int64(binary.BigEndian.Uint64(v[8:])),
	}, true, nil
}

// HistorySynced returns when the history import last finished a pass with
// nothing left to import; ok is false if it never did.
func (s *Store) HistorySynced() (t time.Time, ok bool, err error) {
	v, closer, err := s.db.Get(keyHistorySynced)
	if errors.Is(err, pebble.ErrNotFound) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, err
	}
	defer closer.Close()
	if len(v) != 8 {
		return time.Time{}, false, errors.New("store: bad history mark")
	}
	return time.Unix(int64(binary.BigEndian.Uint64(v)), 0).UTC(), true, nil
}

// SetHistorySynced records a finished pass of the history import.
func (s *Store) SetHistorySynced(t time.Time) error {
	return s.db.Set(keyHistorySynced, u64(uint64(t.Unix())), pebble.Sync)
}

// PutHistory stores killmails from R2Z2's history archive that are not
// stored yet. A killmail already stored keeps its copy: if it came from the
// live feed it has zKillboard's values, which the archive lacks.
func (s *Store) PutHistory(kms []Killmail) (inserted int, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.db.NewBatch()
	defer b.Close()
	iw := s.newIntelWriter(b)
	var activityCounted int64
	delta := map[killmail.Day]int64{}
	for _, km := range kms {
		known, err := s.exists(km.ID)
		if err != nil {
			return 0, err
		}
		if known {
			continue
		}
		b.Set(killmailKey(km.ID), encodeRecord(SourceHistory, km.Record), nil)
		b.Set(dayKey(km.Day, km.ID), nil, nil)
		b.Set(pendingKey(km.ID), nil, nil)
		s.index(b, km)
		s.valueNew(b, km.ID, km.Record)
		s.statsNew(b, km.ID, km.Record)
		s.monthlyNew(b, km.ID, km.Record)
		activityCounted += s.activityNew(b, km)
		if err := iw.add(km.ID, km.Record); err != nil {
			return 0, err
		}
		delta[km.Day]++
		inserted++
	}
	if inserted == 0 {
		return 0, nil
	}
	s.setCounts(b, delta)
	if err := b.Commit(pebble.Sync); err != nil {
		return 0, err
	}
	s.applyCounts(delta)
	s.intelStored.Add(iw.counted)
	s.activityStored.Add(activityCounted)
	return inserted, nil
}

// setCounts writes the day counters plus delta into b. Called with mu held.
func (s *Store) setCounts(b *pebble.Batch, delta map[killmail.Day]int64) {
	s.countsMu.RLock()
	defer s.countsMu.RUnlock()
	for day, d := range delta {
		b.Set(countKey(day), u64(uint64(s.counts[day]+d)), nil)
	}
}

func (s *Store) applyCounts(delta map[killmail.Day]int64) {
	s.countsMu.Lock()
	defer s.countsMu.Unlock()
	for day, d := range delta {
		s.counts[day] += d
		s.total.Add(d)
	}
}

// Cursor returns the next R2Z2 sequence to fetch. ok is false before the
// first one was set.
func (s *Store) Cursor() (next int64, ok bool, err error) {
	v, closer, err := s.db.Get(keyCursor)
	if errors.Is(err, pebble.ErrNotFound) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	defer closer.Close()
	if len(v) != 8 {
		return 0, false, errors.New("store: bad cursor")
	}
	return int64(binary.BigEndian.Uint64(v)), true, nil
}

// SetCursor moves the R2Z2 cursor without storing a killmail: on the first
// start, and past sequences that do not exist.
func (s *Store) SetCursor(next int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.db.Set(keyCursor, u64(uint64(next)), pebble.Sync)
}

// DayState returns the history import state of a day.
func (s *Store) DayState(day killmail.Day) (DayState, bool, error) {
	v, closer, err := s.db.Get(dayStateKey(day))
	if errors.Is(err, pebble.ErrNotFound) {
		return DayState{}, false, nil
	}
	if err != nil {
		return DayState{}, false, err
	}
	defer closer.Close()
	var st DayState
	if err := json.Unmarshal(v, &st); err != nil {
		return DayState{}, false, fmt.Errorf("day %s: %w", day, err)
	}
	return st, true, nil
}

// SetDayState records the history import of a day.
func (s *Store) SetDayState(day killmail.Day, st DayState) error {
	v, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return s.db.Set(dayStateKey(day), v, pebble.Sync)
}

// DayStates returns the history import state of every imported day.
func (s *Store) DayStates() (map[killmail.Day]DayState, error) {
	it, err := s.db.NewIter(prefixBounds([]byte{prefixDayState}))
	if err != nil {
		return nil, err
	}
	out := map[killmail.Day]DayState{}
	for it.First(); it.Valid(); it.Next() {
		k := it.Key()
		if len(k) != 5 {
			continue
		}
		var st DayState
		if err := json.Unmarshal(it.Value(), &st); err != nil {
			it.Close()
			return nil, err
		}
		out[killmail.Day(binary.BigEndian.Uint32(k[1:]))] = st
	}
	return out, it.Close()
}

// Counts returns how many killmails are stored for each day.
func (s *Store) Counts() map[killmail.Day]int64 {
	s.countsMu.RLock()
	defer s.countsMu.RUnlock()
	out := make(map[killmail.Day]int64, len(s.counts))
	for d, n := range s.counts {
		out[d] = n
	}
	return out
}

// Count returns how many killmails are stored for a day.
func (s *Store) Count(day killmail.Day) int64 {
	s.countsMu.RLock()
	defer s.countsMu.RUnlock()
	return s.counts[day]
}

// Total returns how many killmails are stored.
func (s *Store) Total() int64 { return s.total.Load() }

// LastSequence returns the newest R2Z2 sequence stored and its upload time
// (Unix seconds); 0 before the first.
func (s *Store) LastSequence() (seq, uploadedAt int64) {
	return s.lastSeq.Load(), s.lastUploaded.Load()
}

// Changed returns a channel closed at the next PutLive.
func (s *Store) Changed() <-chan struct{} {
	s.changedMu.Lock()
	defer s.changedMu.Unlock()
	return s.changed
}

func (s *Store) notify() {
	s.changedMu.Lock()
	close(s.changed)
	s.changed = make(chan struct{})
	s.changedMu.Unlock()
}

// ScanIDs calls fn for up to limit killmails with an ID above after, in ID
// order. The record passed to fn is valid only during the call.
func (s *Store) ScanIDs(after int64, limit int, fn func(id int64, rec []byte) error) error {
	it, err := s.db.NewIter(prefixBounds([]byte{prefixKillmail}))
	if err != nil {
		return err
	}
	defer it.Close()
	n := 0
	for ok := it.SeekGE(killmailKey(after + 1)); ok && n < limit; ok = it.Next() {
		k := it.Key()
		if len(k) != 9 {
			continue
		}
		rec, _, err := decodeRecord(it.Value())
		if err != nil {
			return err
		}
		if err := fn(int64(binary.BigEndian.Uint64(k[1:])), rec); err != nil {
			return err
		}
		n++
	}
	return it.Error()
}

// ScanDay calls fn for every killmail of a day (by killmail_time, UTC) in
// ID order. The record passed to fn is valid only during the call.
func (s *Store) ScanDay(day killmail.Day, fn func(id int64, rec []byte) error) error {
	var prefix [5]byte
	prefix[0] = prefixDay
	binary.BigEndian.PutUint32(prefix[1:], uint32(day))
	it, err := s.db.NewIter(prefixBounds(prefix[:]))
	if err != nil {
		return err
	}
	defer it.Close()
	for it.First(); it.Valid(); it.Next() {
		k := it.Key()
		if len(k) != 13 {
			continue
		}
		id := int64(binary.BigEndian.Uint64(k[5:]))
		if err := s.withRecord(id, func(rec []byte) error { return fn(id, rec) }); err != nil {
			return err
		}
	}
	return it.Error()
}

// FeedEntry is one killmail of the R2Z2 feed as this server stored it.
type FeedEntry struct {
	Sequence   int64
	UploadedAt int64
	ID         int64
	Record     []byte // valid only during the callback
}

// ScanFeed calls fn for up to limit feed entries with a sequence above
// after, in sequence order. A killmail zKillboard sent twice appears twice,
// both times with its newest record.
func (s *Store) ScanFeed(after int64, limit int, fn func(FeedEntry) error) error {
	it, err := s.db.NewIter(prefixBounds([]byte{prefixFeed}))
	if err != nil {
		return err
	}
	defer it.Close()
	n := 0
	for ok := it.SeekGE(feedKey(after + 1)); ok && n < limit; ok = it.Next() {
		k, v := it.Key(), it.Value()
		if len(k) != 9 || len(v) != 16 {
			continue
		}
		e := FeedEntry{
			Sequence:   int64(binary.BigEndian.Uint64(k[1:])),
			ID:         int64(binary.BigEndian.Uint64(v[:8])),
			UploadedAt: int64(binary.BigEndian.Uint64(v[8:])),
		}
		err := s.withRecord(e.ID, func(rec []byte) error {
			e.Record = rec
			return fn(e)
		})
		if err != nil {
			return err
		}
		n++
	}
	return it.Error()
}

// withRecord calls fn with the stored record of id, or not at all when it
// is missing.
func (s *Store) withRecord(id int64, fn func(rec []byte) error) error {
	v, closer, err := s.db.Get(killmailKey(id))
	if errors.Is(err, pebble.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	defer closer.Close()
	rec, _, err := decodeRecord(v)
	if err != nil {
		return fmt.Errorf("killmail %d: %w", id, err)
	}
	return fn(rec)
}

// Metrics returns Pebble's metrics.
func (s *Store) Metrics() *pebble.Metrics { return s.db.Metrics() }

// prefixName keys the name cache of the compatibility layer: n <id:8>.
const prefixName = 'n'

// Names returns the cached name records of the given IDs (see package
// names); IDs without one are left out.
func (s *Store) Names(ids []int64) (map[int64][]byte, error) {
	out := make(map[int64][]byte, len(ids))
	for _, id := range ids {
		v, closer, err := s.db.Get(nameKey(id))
		if errors.Is(err, pebble.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out[id] = append([]byte(nil), v...)
		closer.Close()
	}
	return out, nil
}

// PutNames caches name records. They are not synced: a crash loses at most
// the last few, which are asked again.
func (s *Store) PutNames(recs map[int64][]byte) error {
	b := s.db.NewBatch()
	defer b.Close()
	for id, v := range recs {
		b.Set(nameKey(id), v, nil)
	}
	return b.Commit(pebble.NoSync)
}

func nameKey(id int64) []byte {
	k := make([]byte, 9)
	k[0] = prefixName
	binary.BigEndian.PutUint64(k[1:], uint64(id))
	return k
}

func encodeRecord(src Source, rec []byte) []byte {
	v := make([]byte, 2+len(rec))
	v[0] = formatJSON
	v[1] = byte(src)
	copy(v[2:], rec)
	return v
}

func decodeRecord(v []byte) ([]byte, Source, error) {
	if len(v) < 2 || v[0] != formatJSON {
		return nil, 0, errors.New("store: unknown record format")
	}
	return v[2:], Source(v[1]), nil
}

func killmailKey(id int64) []byte {
	k := make([]byte, 9)
	k[0] = prefixKillmail
	binary.BigEndian.PutUint64(k[1:], uint64(id))
	return k
}

func dayKey(day killmail.Day, id int64) []byte {
	k := make([]byte, 13)
	k[0] = prefixDay
	binary.BigEndian.PutUint32(k[1:], uint32(day))
	binary.BigEndian.PutUint64(k[5:], uint64(id))
	return k
}

func feedKey(seq int64) []byte {
	k := make([]byte, 9)
	k[0] = prefixFeed
	binary.BigEndian.PutUint64(k[1:], uint64(seq))
	return k
}

func countKey(day killmail.Day) []byte {
	k := make([]byte, 5)
	k[0] = prefixCount
	binary.BigEndian.PutUint32(k[1:], uint32(day))
	return k
}

func dayStateKey(day killmail.Day) []byte {
	k := make([]byte, 5)
	k[0] = prefixDayState
	binary.BigEndian.PutUint32(k[1:], uint32(day))
	return k
}

func u64(n uint64) []byte {
	b := make([]byte, 8)
	binary.BigEndian.PutUint64(b, n)
	return b
}

// prefixBounds returns iterator bounds covering every key that starts with
// prefix. A day can end in 0xff, so the upper bound carries.
func prefixBounds(prefix []byte) *pebble.IterOptions {
	upper := append([]byte(nil), prefix...)
	for i := len(upper) - 1; i >= 0; i-- {
		if upper[i] != 0xff {
			upper[i]++
			return &pebble.IterOptions{LowerBound: prefix, UpperBound: upper[:i+1]}
		}
	}
	return &pebble.IterOptions{LowerBound: prefix}
}

type pebbleLogger struct{ log *slog.Logger }

func (l pebbleLogger) Infof(format string, args ...any) {
	l.log.Debug(fmt.Sprintf(format, args...), "component", "pebble")
}

func (l pebbleLogger) Errorf(format string, args ...any) {
	l.log.Error(fmt.Sprintf(format, args...), "component", "pebble")
}

func (l pebbleLogger) Fatalf(format string, args ...any) {
	l.log.Error(fmt.Sprintf(format, args...), "component", "pebble")
	panic(fmt.Sprintf(format, args...))
}
