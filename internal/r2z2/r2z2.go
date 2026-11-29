// Package r2z2 reads zKillboard's R2Z2 service: the live feed of numbered
// killmail files under /ephemeral and the daily archives under /history.
//
// zKillboard's terms (https://zkillboard.com/api/docs): a non-empty
// User-Agent, compression, at most 15 requests a second per IP (an hour's
// ban past it), and at least six seconds before asking again for a
// sequence that answered 404. We count on 10, not 15, because we don't
// trust the figure. R2Z2 also bans an IP that collects too many 404s (the
// answer reads "temporarily blocked for excessive 404 responses"), so two
// readers behind one IP must wait twelve seconds each. Client.Limiter
// enforces the request rate; the wait after a 404 is the caller's job.
package r2z2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/time/rate"

	"github.com/dedo1911/eve-kills-server/internal/killmail"
)

// DefaultBaseURL is zKillboard's R2Z2 host.
const DefaultBaseURL = "https://r2z2.zkillboard.com"

// ErrNotFound is a 404: a sequence not published yet (or expired), or a day
// without an archive.
var ErrNotFound = errors.New("r2z2: not found")

// StatusError is an answer other than 200 and 404.
type StatusError struct {
	Status     int
	RetryAfter time.Duration
}

func (e *StatusError) Error() string { return fmt.Sprintf("r2z2: HTTP %d", e.Status) }

// Client makes requests to R2Z2.
type Client struct {
	BaseURL   string
	HTTP      *http.Client
	UserAgent string
	// Observe, when set, is called after every request with the kind of
	// request ("sequence", "ephemeral", "totals", "hashes", "raw"), the
	// status code (0 for a transport error) and the time it took.
	Observe func(kind string, status int, took time.Duration)
	// Limiter, when set, is waited on before every request, so the live
	// feed, its backfill and the history import share one budget.
	Limiter *rate.Limiter
	// BlockFor is how long every request waits after a 403 or a 429 that
	// asks for less (zKillboard bans an IP over its limit for an hour).
	BlockFor time.Duration
	// UrgentGrace is how long requests without the Urgent mark keep
	// waiting after an urgent one ends, so the live feed can send its next
	// request before them while it catches up. Default 1s.
	UrgentGrace time.Duration

	mu           sync.Mutex
	blockedUntil time.Time
	urgent       atomic.Int32
	lastUrgent   atomic.Int64
}

type urgentKey struct{}

// Urgent marks a context whose requests go before the others: while one is
// waiting or running, and for UrgentGrace after it, the requests without
// the mark wait. The live feed uses it, so a big fight is read at the full
// rate while the backfill and the history import pause.
func Urgent(ctx context.Context) context.Context {
	return context.WithValue(ctx, urgentKey{}, true)
}

func isUrgent(ctx context.Context) bool {
	v, _ := ctx.Value(urgentKey{}).(bool)
	return v
}

// BlockedUntil returns when requests resume after a 403 or 429; zero when
// they are not held.
func (c *Client) BlockedUntil() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	if time.Now().After(c.blockedUntil) {
		return time.Time{}
	}
	return c.blockedUntil
}

// wait holds a request until the client is not blocked, no urgent request
// goes first, and the limiter has a token.
func (c *Client) wait(ctx context.Context, urgent bool) error {
	if until := c.BlockedUntil(); !until.IsZero() {
		if !sleepCtx(ctx, time.Until(until)) {
			return ctx.Err()
		}
	}
	if c.Limiter == nil {
		return nil
	}
	if !urgent {
		grace := c.UrgentGrace
		if grace <= 0 {
			grace = time.Second
		}
		for c.urgent.Load() > 0 || time.Since(time.Unix(0, c.lastUrgent.Load())) < grace {
			if !sleepCtx(ctx, 50*time.Millisecond) {
				return ctx.Err()
			}
		}
	}
	return c.Limiter.Wait(ctx)
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func (c *Client) block(retryAfter time.Duration) {
	d := max(retryAfter, c.BlockFor)
	if d <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if until := time.Now().Add(d); until.After(c.blockedUntil) {
		c.blockedUntil = until
	}
}

// Ephemeral is one file of the live feed.
type Ephemeral struct {
	KillmailID int64           `json:"killmail_id"`
	Hash       string          `json:"hash"`
	ESI        json.RawMessage `json:"esi"`
	ZKB        json.RawMessage `json:"zkb"`
	SequenceID int64           `json:"sequence_id"`
	UploadedAt int64           `json:"uploaded_at"`
}

// Sequence returns the feed's pointer: a recent sequence, updated every 51
// killmails, so up to 51 behind the newest file.
func (c *Client) Sequence(ctx context.Context) (int64, error) {
	var v struct {
		Sequence int64 `json:"sequence"`
	}
	err := c.get(ctx, "sequence", "/ephemeral/sequence.json", 15*time.Second, func(r io.Reader) error {
		return json.NewDecoder(r).Decode(&v)
	})
	if err != nil {
		return 0, err
	}
	if v.Sequence <= 0 {
		return 0, errors.New("r2z2: sequence.json has no sequence")
	}
	return v.Sequence, nil
}

// Ephemeral fetches one file of the live feed.
func (c *Client) Ephemeral(ctx context.Context, seq int64) (*Ephemeral, error) {
	var e Ephemeral
	err := c.get(ctx, "ephemeral", "/ephemeral/"+strconv.FormatInt(seq, 10)+".json", 15*time.Second, func(r io.Reader) error {
		return json.NewDecoder(r).Decode(&e)
	})
	if err != nil {
		return nil, err
	}
	return &e, nil
}

// Totals returns the number of archived killmails of every day.
func (c *Client) Totals(ctx context.Context) (map[killmail.Day]int, error) {
	var raw map[string]int
	err := c.get(ctx, "totals", "/history/totals.json", time.Minute, func(r io.Reader) error {
		return json.NewDecoder(r).Decode(&raw)
	})
	if err != nil {
		return nil, err
	}
	out := make(map[killmail.Day]int, len(raw))
	for k, n := range raw {
		d, err := killmail.ParseDay(k)
		if err != nil {
			return nil, fmt.Errorf("r2z2: totals.json: %w", err)
		}
		out[d] = n
	}
	return out, nil
}

// Hashes returns the ID and hash of every killmail of a day.
func (c *Client) Hashes(ctx context.Context, day killmail.Day) (map[int64]string, error) {
	var raw map[string]string
	err := c.get(ctx, "hashes", "/history/"+day.String()+".json", 2*time.Minute, func(r io.Reader) error {
		return json.NewDecoder(r).Decode(&raw)
	})
	if err != nil {
		return nil, err
	}
	out := make(map[int64]string, len(raw))
	for k, h := range raw {
		id, err := strconv.ParseInt(k, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("r2z2: history %s: bad id %q", day, k)
		}
		out[id] = h
	}
	return out, nil
}

// Raw streams the archive of a day, an object from killmail ID to the ESI
// killmail, calling fn for each. A busy day is 100 MB of JSON, so it is
// never held whole. fn must not keep esi past the call unless it copies
// it; returning an error stops the stream.
func (c *Client) Raw(ctx context.Context, day killmail.Day, fn func(id int64, esi json.RawMessage) error) error {
	return c.get(ctx, "raw", "/history/raw/"+day.String()+".json", 10*time.Minute, func(r io.Reader) error {
		dec := json.NewDecoder(r)
		if t, err := dec.Token(); err != nil {
			return err
		} else if t != json.Delim('{') {
			return fmt.Errorf("r2z2: raw %s: not an object", day)
		}
		var esi json.RawMessage
		for dec.More() {
			t, err := dec.Token()
			if err != nil {
				return err
			}
			key, _ := t.(string)
			id, err := strconv.ParseInt(key, 10, 64)
			if err != nil {
				return fmt.Errorf("r2z2: raw %s: bad id %q", day, key)
			}
			esi = esi[:0]
			if err := dec.Decode(&esi); err != nil {
				return err
			}
			if err := fn(id, esi); err != nil {
				return err
			}
		}
		_, err := dec.Token()
		return err
	})
}

func (c *Client) get(ctx context.Context, kind, path string, timeout time.Duration, read func(io.Reader) error) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	base := c.BaseURL
	if base == "" {
		base = DefaultBaseURL
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(base, "/")+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", c.UserAgent)
	req.Header.Set("Accept", "application/json")
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	urgent := isUrgent(ctx)
	if urgent {
		c.urgent.Add(1)
		defer func() {
			c.lastUrgent.Store(time.Now().UnixNano())
			c.urgent.Add(-1)
		}()
	}
	if err := c.wait(ctx, urgent); err != nil {
		return err
	}
	start := time.Now()
	resp, err := hc.Do(req)
	status := 0
	if resp != nil {
		status = resp.StatusCode
	}
	defer func() {
		if c.Observe != nil {
			c.Observe(kind, status, time.Since(start))
		}
	}()
	if err != nil {
		return fmt.Errorf("r2z2: %s: %w", path, err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return ErrNotFound
	case resp.StatusCode != http.StatusOK:
		io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		se := &StatusError{Status: resp.StatusCode, RetryAfter: retryAfter(resp.Header.Get("Retry-After"))}
		if se.Status == http.StatusTooManyRequests || se.Status == http.StatusForbidden {
			c.block(se.RetryAfter)
		}
		return se
	}
	// A Cloudflare challenge answers 200 with a page, not JSON.
	if ct := resp.Header.Get("Content-Type"); ct != "" && !strings.Contains(ct, "json") {
		return fmt.Errorf("r2z2: %s: content type %q", path, ct)
	}
	if err := read(resp.Body); err != nil {
		return fmt.Errorf("r2z2: %s: %w", path, err)
	}
	return nil
}

func retryAfter(v string) time.Duration {
	if v == "" {
		return 0
	}
	if n, err := strconv.Atoi(v); err == nil && n > 0 {
		return time.Duration(n) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}
