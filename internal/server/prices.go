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
	if !on {
		return rec
	}
	q, ok, err := s.store.Prices(id)
	if err != nil {
		s.log.Error("prices", "killmail_id", id, "err", err)
		return rec
	}
	if !ok {
		return rec
	}
	obj, err := store.AppendPricesJSON(nil, q)
	if err != nil {
		s.log.Error("prices", "killmail_id", id, "err", err)
		return rec
	}
	return insertPrices(rec, obj)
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
