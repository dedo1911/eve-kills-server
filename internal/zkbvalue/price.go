// Package zkbvalue computes zKillboard's killmail values (fittedValue,
// droppedValue, destroyedValue, totalValue, totalDroppableValue) for
// killmails R2Z2's daily archive brought in without them. It ports
// zKillboard's own code (github.com/zKillboard/zKillboard, commit f90a16e8
// of 2026-11-26): Price::getItemPrice and Build::getItemPrice for the price
// of a type on a date, and the value sums of cron/3.queueProcess.php. The
// price history is zKillboard's, from https://zkillboard.com/api/prices/{id}/.
//
// The package is pure: the history comes through Pricer.History, the static
// data through Pricer.SDE.
package zkbvalue

import (
	"errors"
	"math"
	"sort"
	"time"
)

// TypeInfo is what the price rule reads about a type.
type TypeInfo struct {
	Group    int32
	Category int32
	Name     string
}

// Blueprint is the manufacturing recipe of a product, as zKillboard reads
// it: each material's quantity already at ME 10, max(1, ceil(0.9 q)).
type Blueprint struct {
	Quantity  int64
	Materials map[int32]int64
}

// SDE is the static data the rule needs.
type SDE struct {
	Types map[int32]TypeInfo
	// Blueprints by product type ID.
	Blueprints map[int32]Blueprint
	// Dogma holds the three attributes the kill points read.
	Dogma map[int32]Dogma
}

// Dogma is what the kill points read of a type's dogma attributes.
type Dogma struct {
	MetaLevel float64 // 633
	Heat      bool    // 1211 (heat damage) is set: a module that overloads
	RigSize   float64 // 1547, 0 when unset
}

// Series is zKillboard's daily price history of a type: one value per UTC
// date it has, oldest first. Zero values are kept, because zKillboard counts
// them in how far back it looks.
type Series struct {
	Days   []int32 // days since 1970-01-01
	Prices []float64
}

// EpochDay returns the UTC day of t, counted from 1970-01-01.
func EpochDay(t time.Time) int32 { return int32(math.Floor(float64(t.Unix()) / 86400)) }

// ErrNoHistory is what a History function returns when it cannot give a
// series now, for example while zKillboard holds requests. The killmail is
// computed later.
var ErrNoHistory = errors.New("zkbvalue: price history not available")

// Pricer prices types on dates. It remembers what it computed for a day, so
// one Pricer should serve killmails in roughly time order.
type Pricer struct {
	SDE *SDE
	// History returns the price history of a type. A type zKillboard has
	// no history for is an empty series, not an error.
	History func(typeID int32) (*Series, error)
	// FullHistory prices a killmail with the whole history. Without it
	// Values uses only the days before the kill's price day, the history
	// zKillboard had when the killmail came in and it computed the values
	// it still serves: measured on live killmails, that is within a few
	// tenths of a percent of zKillboard's totalValue, the whole history
	// several percent off.
	FullHistory bool

	cutoff int32
	market map[dayKey]float64
	build  map[dayKey]float64
}

// SetCutoff makes the rule ignore history from that day on (0: none).
func (p *Pricer) SetCutoff(day int32) {
	if day != p.cutoff {
		p.cutoff = day
		p.market, p.build = nil, nil
	}
}

type dayKey struct {
	typeID int32
	day    int32
}

// maxMemo bounds the two memo maps; past it they start over.
const maxMemo = 200_000

// window is how many daily prices zKillboard averages.
const window = 34

// parseKM reads a date the way PHP's strtotime reads zKillboard's: either
// a killmail time without its zone ("2026-11-20T10:00:00") or a bare date,
// both UTC.
func parseKM(km string) time.Time {
	for _, layout := range []string{"2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02"} {
		if t, err := time.Parse(layout, km); err == nil {
			return t
		}
	}
	return time.Time{}
}

// KMDate is the date string zKillboard passes around for a killmail time.
func KMDate(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05") }

// ItemPrice is Price::getItemPrice: the price of a type for a killmail of
// that time (KMDate), or a bare date as Build passes it.
func (p *Pricer) ItemPrice(typeID int32, km string) (float64, error) {
	return p.itemPrice(typeID, km, 0)
}

func (p *Pricer) itemPrice(typeID int32, km string, depth int) (float64, error) {
	info := p.SDE.Types[typeID]
	if info.Category == 91 { // SKINs are worth nothing
		return 0.01, nil
	}
	if price, ok, err := p.fixedPrice(typeID, info, km, depth); err != nil || ok {
		return price, err
	}
	if typeID == 2233 { // Customs Office Gantry, the only calculated price
		var total float64
		for _, part := range []struct {
			id    int32
			times float64
		}{{3962, 1}, {2867, 8}, {2871, 8}, {2876, 8}, {2872, 8}} {
			v, err := p.itemPrice(part.id, km, depth)
			if err != nil {
				return 0, err
			}
			total += v * part.times
		}
		return total, nil
	}
	if info.Category == 66 { // every rig is priced at its build cost
		v, err := p.buildPrice(typeID, km, depth)
		if err != nil {
			return 0, err
		}
		if v > 0.01 {
			return v, nil
		}
	}
	return p.marketPrice(typeID, km, depth)
}

// marketPrice is the history part of Price::getItemPrice.
func (p *Pricer) marketPrice(typeID int32, km string, depth int) (float64, error) {
	t := parseKM(km)
	// Back one hour, as zKillboard does for the CREST cache.
	priceTime := t.Add(-3601 * time.Second)
	day := EpochDay(priceTime)
	key := dayKey{typeID, day}
	if v, ok := p.market[key]; ok {
		return v, nil
	}
	s, err := p.History(typeID)
	if err != nil {
		return 0, err
	}
	if p.cutoff != 0 {
		s = s.Before(p.cutoff)
	}
	avg := Average(s.window(day))
	if avg <= 0.01 {
		// No usable price: zKillboard builds it, from the price date.
		v, err := p.buildPrice(typeID, priceTime.UTC().Format("2006-01-02"), depth)
		if err != nil {
			return 0, err
		}
		avg = v
	}
	if dp, ok := s.on(day); ok && dp > 0 && dp < avg {
		avg = dp
	}
	if p.market == nil || len(p.market) > maxMemo {
		p.market = map[dayKey]float64{}
	}
	p.market[key] = avg
	return avg, nil
}

// window returns the prices zKillboard averages for a day: walking back one
// day at a time from it, at most as many days as the history has entries,
// the first 34 non-zero prices it meets.
func (s *Series) window(day int32) []float64 {
	n := len(s.Days)
	// The walk covers day, day-1, ... down to day-n+1 (just day when the
	// history is empty).
	lo := day - int32(max(n, 1)) + 1
	hi := sort.Search(n, func(i int) bool { return s.Days[i] > day }) // first after day
	var out []float64
	for i := hi - 1; i >= 0 && s.Days[i] >= lo && len(out) < window; i-- {
		if s.Prices[i] != 0 {
			out = append(out, s.Prices[i])
		}
	}
	return out
}

// Before returns the part of the series before a day, sharing its arrays.
func (s *Series) Before(day int32) *Series {
	i := sort.Search(len(s.Days), func(i int) bool { return s.Days[i] >= day })
	return &Series{Days: s.Days[:i], Prices: s.Prices[:i]}
}

// on returns the price recorded for exactly that day.
func (s *Series) on(day int32) (float64, bool) {
	i := sort.Search(len(s.Days), func(i int) bool { return s.Days[i] >= day })
	if i < len(s.Days) && s.Days[i] == day {
		return s.Prices[i], true
	}
	return 0, false
}

// Average is zKillboard's average of up to 34 daily prices: with all 34 the
// two lowest and two highest go, with more than 6 the two highest go, and
// none gives 0.01. Rounded to the cent.
func Average(prices []float64) float64 {
	s := append([]float64(nil), prices...)
	sort.Float64s(s)
	switch {
	case len(s) == window:
		s = s[2 : window-2]
	case len(s) > 6:
		s = s[:len(s)-2]
	}
	if len(s) == 0 {
		return 0.01
	}
	var sum float64
	for _, v := range s {
		sum += v
	}
	return Round2(sum / float64(len(s)))
}

// Round2 rounds to the cent like PHP's round($x, 2): halves away from zero.
func Round2(x float64) float64 { return math.Round(x*100) / 100 }

// buildPrice is Build::getItemPrice: the cost of the materials of the
// type's blueprint at ME 10, priced on the date of km (a bare date is used
// as is, as Build does with substr($kmDate, 0, 10)).
func (p *Pricer) buildPrice(typeID int32, km string, depth int) (float64, error) {
	if depth > 4 {
		return 0.01, nil
	}
	info := p.SDE.Types[typeID]
	if containsSkin(info.Name) {
		return 0.01, nil
	}
	date := km
	if len(date) > 10 {
		date = date[:10]
	}
	t := parseKM(date)
	key := dayKey{typeID, EpochDay(t)}
	if v, ok := p.build[key]; ok {
		return v, nil
	}
	bp, ok := p.SDE.Blueprints[typeID]
	price := 0.01
	if ok && len(bp.Materials) > 0 {
		price = 0
		for _, mat := range sortedKeys(bp.Materials) {
			if mat == typeID {
				continue
			}
			v, err := p.itemPrice(mat, date, depth+1)
			if err != nil {
				return 0, err
			}
			price += v * float64(bp.Materials[mat])
		}
		price /= float64(max(1, bp.Quantity))
	}
	if p.build == nil || len(p.build) > maxMemo {
		p.build = map[dayKey]float64{}
	}
	p.build[key] = price
	return price, nil
}

func containsSkin(name string) bool {
	for i := 0; i+6 <= len(name); i++ {
		if name[i:i+6] == " SKIN " {
			return true
		}
	}
	return false
}

func sortedKeys(m map[int32]int64) []int32 {
	out := make([]int32, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}
