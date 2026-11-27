// Package zkbprices reads zKillboard's price history of a type,
// https://zkillboard.com/api/prices/{typeID}/: the daily prices zKillboard
// values killmails with, and stores it compactly.
//
// zKillboard asks API clients to identify themselves, space requests out,
// cache, and honour Retry-After on a 429; an access block (403) means stop.
// The client waits on a limiter before every request and holds every
// request after a 429 or a 403.
package zkbprices

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/dedo1911/eve-kills-server/internal/zkbvalue"
)

// DefaultBaseURL is zKillboard.
const DefaultBaseURL = "https://zkillboard.com"

// Doc is a type's price history as fetched.
type Doc struct {
	Series    zkbvalue.Series
	Current   float64
	FetchedAt time.Time
}

// Client fetches price histories.
type Client struct {
	BaseURL   string
	HTTP      *http.Client
	UserAgent string
	// Limiter is waited on before every request.
	Limiter *rate.Limiter
	// BlockFor is how long every request waits after a 429 without
	// Retry-After; a 403 holds them four times as long.
	BlockFor time.Duration
	// Observe, when set, sees every response: status 0 is a transport
	// error.
	Observe func(status int, took time.Duration)

	mu           sync.Mutex
	blockedUntil time.Time
}

// ErrBlocked means zKillboard asked us to wait, or blocked us.
var ErrBlocked = errors.New("zkbprices: zKillboard holds requests")

// BlockedUntil returns when requests resume after a 429 or 403, zero when
// they are not held.
func (c *Client) BlockedUntil() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	if time.Now().After(c.blockedUntil) {
		return time.Time{}
	}
	return c.blockedUntil
}

func (c *Client) block(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if until := time.Now().Add(d); until.After(c.blockedUntil) {
		c.blockedUntil = until
	}
}

// Fetch returns the price history of a type. While requests are held it
// returns ErrBlocked at once.
func (c *Client) Fetch(ctx context.Context, typeID int32) (*Doc, error) {
	if !c.BlockedUntil().IsZero() {
		return nil, ErrBlocked
	}
	if c.Limiter != nil {
		if err := c.Limiter.Wait(ctx); err != nil {
			return nil, err
		}
	}
	base := c.BaseURL
	if base == "" {
		base = DefaultBaseURL
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/api/prices/%d/", strings.TrimRight(base, "/"), typeID), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", c.UserAgent)
	req.Header.Set("Accept", "application/json")
	start := time.Now()
	resp, err := c.HTTP.Do(req)
	if err != nil {
		c.observe(0, start)
		return nil, fmt.Errorf("zkbprices: %w", err)
	}
	defer resp.Body.Close()
	c.observe(resp.StatusCode, start)
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		c.block(max(retryAfter(resp.Header.Get("Retry-After")), c.BlockFor))
		return nil, ErrBlocked
	case resp.StatusCode == http.StatusForbidden:
		c.block(max(retryAfter(resp.Header.Get("Retry-After")), 4*c.BlockFor))
		return nil, ErrBlocked
	case resp.StatusCode == http.StatusNotFound:
		return &Doc{FetchedAt: time.Now()}, nil
	case resp.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("zkbprices: type %d: HTTP %d", typeID, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, fmt.Errorf("zkbprices: type %d: %w", typeID, err)
	}
	doc, err := Parse(body)
	if err != nil {
		return nil, fmt.Errorf("zkbprices: type %d: %w", typeID, err)
	}
	doc.FetchedAt = time.Now()
	return doc, nil
}

func (c *Client) observe(status int, start time.Time) {
	if c.Observe != nil {
		c.Observe(status, time.Since(start))
	}
}

func retryAfter(v string) time.Duration {
	if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
		return time.Duration(n) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		return time.Until(t)
	}
	return 0
}

var dateKey = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

// Parse reads zKillboard's answer: {"typeID": 34, "2007-12-05": 3.7, ...,
// "currentPrice": 4.08}. Every date is kept, zero prices too, because
// zKillboard counts them in how far back it looks.
func Parse(body []byte) (*Doc, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, err
	}
	doc := &Doc{}
	if v, ok := raw["currentPrice"]; ok {
		doc.Current, _ = number(v)
	}
	type dp struct {
		day   int32
		price float64
	}
	var all []dp
	for k, v := range raw {
		if !dateKey.MatchString(k) {
			continue
		}
		t, err := time.Parse("2006-01-02", k)
		if err != nil {
			continue
		}
		p, _ := number(v)
		all = append(all, dp{zkbvalue.EpochDay(t), p})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].day < all[j].day })
	doc.Series.Days = make([]int32, len(all))
	doc.Series.Prices = make([]float64, len(all))
	for i, e := range all {
		doc.Series.Days[i], doc.Series.Prices[i] = e.day, e.price
	}
	return doc, nil
}

// number reads a JSON number or a numeric string; anything else is 0.
func number(v json.RawMessage) (float64, bool) {
	var f float64
	if err := json.Unmarshal(v, &f); err == nil {
		return f, true
	}
	var s string
	if err := json.Unmarshal(v, &s); err == nil {
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return f, true
		}
	}
	return 0, false
}

// formatVersion is the first byte of an encoded Doc.
const formatVersion = 1

// Encode writes a Doc compactly: version, fetch time, current price, then
// the days and the prices.
func Encode(d *Doc) []byte {
	n := len(d.Series.Days)
	b := make([]byte, 1+8+8+4+n*4+n*8)
	b[0] = formatVersion
	binary.BigEndian.PutUint64(b[1:], uint64(d.FetchedAt.Unix()))
	binary.BigEndian.PutUint64(b[9:], math.Float64bits(d.Current))
	binary.BigEndian.PutUint32(b[17:], uint32(n))
	off := 21
	for _, day := range d.Series.Days {
		binary.BigEndian.PutUint32(b[off:], uint32(day))
		off += 4
	}
	for _, p := range d.Series.Prices {
		binary.BigEndian.PutUint64(b[off:], math.Float64bits(p))
		off += 8
	}
	return b
}

// Decode reads what Encode wrote.
func Decode(b []byte) (*Doc, error) {
	if len(b) < 21 || b[0] != formatVersion {
		return nil, errors.New("zkbprices: unknown encoding")
	}
	n := int(binary.BigEndian.Uint32(b[17:]))
	if len(b) != 21+n*12 {
		return nil, errors.New("zkbprices: truncated encoding")
	}
	d := &Doc{
		FetchedAt: time.Unix(int64(binary.BigEndian.Uint64(b[1:])), 0),
		Current:   math.Float64frombits(binary.BigEndian.Uint64(b[9:])),
	}
	d.Series.Days = make([]int32, n)
	d.Series.Prices = make([]float64, n)
	off := 21
	for i := range n {
		d.Series.Days[i] = int32(binary.BigEndian.Uint32(b[off:]))
		off += 4
	}
	for i := range n {
		d.Series.Prices[i] = math.Float64frombits(binary.BigEndian.Uint64(b[off:]))
		off += 8
	}
	return d, nil
}
