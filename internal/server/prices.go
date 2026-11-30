package server

import (
	"bytes"
	"net/http"
	"strconv"

	"github.com/dedo1911/eve-kills-server/internal/store"
)

// pricesFlag reads prices=true, which adds the price of every item line to
// the zkb of the killmails a native route answers (see withPrices). ok is
// false after a 400. A POST takes it in the query string too.
func pricesFlag(w http.ResponseWriter, r *http.Request) (on, ok bool) {
	v := r.URL.Query().Get("prices")
	if v == "" {
		return false, true
	}
	on, err := strconv.ParseBool(v)
	if err != nil {
		writeError(w, http.StatusBadRequest, "prices: want true or false")
		return false, false
	}
	return on, true
}

// withPrices returns the record with "prices": {"<typeID>": isk, ...} as
// the last field of its zkb, when on and the killmail has its prices
// stored; else the record as it is. One read of the store per record,
// nothing computed.
func (s *Server) withPrices(on bool, id int64, rec []byte) []byte {
	out, _ := s.pricedRecord(on, id, rec)
	return out
}

// pricedRecord is withPrices, and whether the answer can be cached as
// long as without the flag: false when prices were asked for and the
// killmail has none yet, since it gets them within seconds.
func (s *Server) pricedRecord(on bool, id int64, rec []byte) ([]byte, bool) {
	if !on {
		return rec, true
	}
	q, ok, err := s.store.Prices(id)
	if err != nil {
		s.log.Error("prices", "killmail_id", id, "err", err)
		return rec, false
	}
	if !ok {
		return rec, false
	}
	obj, err := store.AppendPricesJSON(nil, q)
	if err != nil {
		s.log.Error("prices", "killmail_id", id, "err", err)
		return rec, false
	}
	return insertPrices(rec, obj), true
}

// unpricedCache is the Cache-Control of an answer to prices=true where a
// killmail had no prices yet: a cache must not keep it for minutes.
const unpricedCache = "public, max-age=10"

// cacheControl is long, unless prices were asked for and one killmail of
// the answer had none.
func cacheControl(long string, allPriced bool) string {
	if allPriced {
		return long
	}
	return unpricedCache
}

// insertPrices puts "prices": obj at the end of the zkb object, the last
// field of a record (killmail.Build).
func insertPrices(rec, obj []byte) []byte {
	n := len(rec)
	open := []byte(`"zkb":{`)
	i := bytes.LastIndex(rec, open)
	if n < 3 || rec[n-1] != '}' || rec[n-2] != '}' || i < 0 {
		return rec
	}
	out := make([]byte, 0, n+len(obj)+12)
	out = append(out, rec[:n-2]...)
	if i+len(open) != n-2 { // zkb is not {}
		out = append(out, ',')
	}
	out = append(out, `"prices":`...)
	out = append(out, obj...)
	return append(out, '}', '}')
}
