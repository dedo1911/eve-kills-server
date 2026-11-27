package zkbprices

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/time/rate"

	"github.com/dedo1911/eve-kills-server/internal/zkbvalue"
)

// TestCheckAgainstZKillboard compares computed values with zKillboard's on
// real killmails. It runs only with ZKB_CHECK=1 and makes real requests:
// killmails from eve-kills-server (ZKB_CHECK_KILLS, default the public
// instance), the SDE from eve-sde-server, prices and archived killmails'
// values from zKillboard at one request a second, cached on disk
// (ZKB_CHECK_CACHE) so a second run asks for nothing.
//
// ZKB_CHECK_N killmails come from the live feed (ZKB_CHECK_LIVE_DAY) and
// ZKB_CHECK_ARCHIVE_N from each of ZKB_CHECK_ARCHIVE_DAYS.
//
// It checks two samples: killmails of the live feed, whose zkb is
// zKillboard's, and archived killmails, compared with zKillboard's
// /api/killID/{id}/. For each it prints how far the total is, both with
// the whole price history (variant A, Pricer.FullHistory) and with the
// days before the kill's price day only, as zKillboard had it when the
// kill came in (variant B, the default).
func TestCheckAgainstZKillboard(t *testing.T) {
	if os.Getenv("ZKB_CHECK") == "" {
		t.Skip("set ZKB_CHECK=1 to compare with zKillboard (real requests)")
	}
	ctx := t.Context()
	kills := env("ZKB_CHECK_KILLS", "https://eve-kills.dedo1911.xyz")
	sdeURL := env("ZKB_CHECK_SDE", "https://eve-sde.dedo1911.xyz")
	cacheDir := env("ZKB_CHECK_CACHE", filepath.Join(os.TempDir(), "zkb-check-cache"))
	os.MkdirAll(cacheDir, 0o755)
	ua := "eve-kills-server value check (+https://github.com/dedo1911/eve-kills-server)"
	httpc := &http.Client{Timeout: 60 * time.Second}
	limiter := rate.NewLimiter(1, 1)

	sde, err := zkbvalue.LoadSDE(ctx, httpc, sdeURL, ua)
	if err != nil {
		t.Fatal(err)
	}
	client := &Client{HTTP: httpc, UserAgent: ua, Limiter: limiter, BlockFor: time.Minute}
	docs := map[int32]*Doc{}
	history := func(typeID int32) (*Doc, error) {
		if d, ok := docs[typeID]; ok {
			return d, nil
		}
		path := filepath.Join(cacheDir, fmt.Sprintf("price-%d.bin", typeID))
		if b, err := os.ReadFile(path); err == nil {
			if d, err := Decode(b); err == nil {
				docs[typeID] = d
				return d, nil
			}
		}
		d, err := client.Fetch(ctx, typeID)
		if err != nil {
			return nil, err
		}
		os.WriteFile(path, Encode(d), 0o644)
		docs[typeID] = d
		return d, nil
	}

	type sample struct {
		name  string
		recs  []json.RawMessage
		zkill func(id int64) (map[string]any, error)
	}
	n, _ := strconv.Atoi(env("ZKB_CHECK_N", "30"))
	perDay, _ := strconv.Atoi(env("ZKB_CHECK_ARCHIVE_N", strconv.Itoa(max(1, n/3))))
	var samples []sample
	// Live: zkb as zKillboard sent it.
	live := pick(t, kills+"/v1/days/"+env("ZKB_CHECK_LIVE_DAY", "20261120"), n, func(z map[string]any) bool {
		_, ok := z["totalValue"]
		return ok && z["computed"] == nil
	})
	samples = append(samples, sample{"live feed", live, nil})
	for _, d := range strings.Split(env("ZKB_CHECK_ARCHIVE_DAYS", "20200610,20150610,20100610"), ",") {
		recs := pick(t, kills+"/v1/days/"+d, perDay, func(z map[string]any) bool { return true })
		samples = append(samples, sample{"archive " + d, recs, func(id int64) (map[string]any, error) {
			path := filepath.Join(cacheDir, fmt.Sprintf("kill-%d.json", id))
			b, err := os.ReadFile(path)
			if err != nil {
				limiter.Wait(ctx)
				req, _ := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("https://zkillboard.com/api/killID/%d/", id), nil)
				req.Header.Set("User-Agent", ua)
				resp, err := httpc.Do(req)
				if err != nil {
					return nil, err
				}
				defer resp.Body.Close()
				if resp.StatusCode != 200 {
					return nil, fmt.Errorf("killID %d: HTTP %d", id, resp.StatusCode)
				}
				b, _ = readAll(resp)
				os.WriteFile(path, b, 0o644)
			}
			var arr []struct {
				ZKB map[string]any `json:"zkb"`
			}
			if err := json.Unmarshal(b, &arr); err != nil || len(arr) == 0 {
				return nil, fmt.Errorf("killID %d: %s", id, b)
			}
			return arr[0].ZKB, nil
		}})
	}

	var flagN, flagOff int
	for _, s := range samples {
		var errA, errB []float64
		for _, rec := range s.recs {
			var k zkbvalue.Killmail
			if err := json.Unmarshal(rec, &k); err != nil {
				t.Fatal(err)
			}
			var z struct {
				ZKB map[string]any `json:"zkb"`
			}
			json.Unmarshal(rec, &z)
			want := z.ZKB
			if s.zkill != nil {
				if want, err = s.zkill(k.ID); err != nil {
					t.Fatal(err)
				}
			}
			var got [2]zkbvalue.Values
			for v := range 2 {
				p := &zkbvalue.Pricer{SDE: sde, FullHistory: v == 0, History: func(typeID int32) (*zkbvalue.Series, error) {
					d, err := history(typeID)
					if err != nil {
						return nil, err
					}
					return &d.Series, nil
				}}
				if got[v], err = p.Values(&k); err != nil {
					t.Fatal(err)
				}
			}
			// Points and flags, which do not depend on prices.
			f := sde.Flags(&k)
			pts, _ := want["points"].(float64)
			npc, _ := want["npc"].(bool)
			solo, _ := want["solo"].(bool)
			awox, _ := want["awox"].(bool)
			flagN++
			if int64(pts) != f.Points || npc != f.NPC || solo != f.Solo || awox != f.Awox {
				flagOff++
				t.Logf("%s %d flags: zkill points %v npc %v solo %v awox %v | ours %+v", s.name, k.ID, pts, npc, solo, awox, f)
			}
			theirs, _ := want["totalValue"].(float64)
			ra, rb := rel(got[0].Total, theirs), rel(got[1].Total, theirs)
			errA, errB = append(errA, ra), append(errB, rb)
			mark := ""
			if math.Min(ra, rb) > 0.05 {
				mark = "  <-- off"
			}
			t.Logf("%s %d %s: zkill %.2f | A %.2f (%+.2f%%) | B %.2f (%+.2f%%) | fitted zkill %v A %.2f B %.2f%s",
				s.name, k.ID, k.Time.Format("2006-01-02"), theirs, got[0].Total, signed(got[0].Total, theirs), got[1].Total, signed(got[1].Total, theirs),
				want["fittedValue"], got[0].Fitted, got[1].Fitted, mark)
		}
		t.Logf("== %s: %d killmails. A: median %.2f%%, within 1%% %d, within 5%% %d | B: median %.2f%%, within 1%% %d, within 5%% %d",
			s.name, len(errA), 100*median(errA), within(errA, 0.01), within(errA, 0.05), 100*median(errB), within(errB, 0.01), within(errB, 0.05))
	}
	t.Logf("price histories: %d types; points and flags: %d of %d differ", len(docs), flagOff, flagN)
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// pick takes up to n killmails of a day with a victim ship, spread over it.
func pick(t *testing.T, url string, n int, keep func(map[string]any) bool) []json.RawMessage {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var all []json.RawMessage
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	for sc.Scan() {
		var z struct {
			ZKB    map[string]any `json:"zkb"`
			Victim struct {
				Items []any `json:"items"`
			} `json:"victim"`
		}
		if json.Unmarshal(sc.Bytes(), &z) != nil || len(z.Victim.Items) == 0 || !keep(z.ZKB) {
			continue
		}
		all = append(all, append(json.RawMessage(nil), sc.Bytes()...))
	}
	if len(all) == 0 {
		t.Fatalf("%s: no killmails", url)
	}
	var out []json.RawMessage
	step := max(1, len(all)/n)
	for i := 0; i < len(all) && len(out) < n; i += step {
		out = append(out, all[i])
	}
	return out
}

func readAll(resp *http.Response) ([]byte, error) {
	var b strings.Builder
	sc := bufio.NewReader(resp.Body)
	_, err := sc.WriteTo(&b)
	return []byte(b.String()), err
}

func rel(got, want float64) float64 {
	if want == 0 {
		return math.Abs(got)
	}
	return math.Abs(got-want) / want
}

func signed(got, want float64) float64 {
	if want == 0 {
		return 0
	}
	return 100 * (got - want) / want
}

func median(v []float64) float64 {
	if len(v) == 0 {
		return 0
	}
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	return s[len(s)/2]
}

func within(v []float64, limit float64) int {
	n := 0
	for _, x := range v {
		if x <= limit {
			n++
		}
	}
	return n
}

var _ = context.Background
