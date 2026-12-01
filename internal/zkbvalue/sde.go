package zkbvalue

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strings"
)

// LoadSDE reads from eve-sde-server what the price rule and the flags
// need: every type's group and English name, every group's category, the
// manufacturing recipes by product, as zKillboard reads them (the first
// product, each material at ME 10, a later blueprint for the same product
// winning), and three dogma attributes (meta level, heat damage, rig size).
func LoadSDE(ctx context.Context, client *http.Client, baseURL, userAgent string) (*SDE, error) {
	base := strings.TrimRight(baseURL, "/")
	sde := &SDE{Types: map[int32]TypeInfo{}, Blueprints: map[int32]Blueprint{}}

	groups := map[int32]int32{}
	err := lines(ctx, client, base+"/v1/tables/groups?fields=groupID,categoryID", userAgent, func(b []byte) error {
		var g struct {
			Group    int32 `json:"groupID"`
			Category int32 `json:"categoryID"`
		}
		if err := json.Unmarshal(b, &g); err != nil {
			return err
		}
		groups[g.Group] = g.Category
		return nil
	})
	if err != nil {
		return nil, err
	}
	err = lines(ctx, client, base+"/v1/tables/types?fields=typeID,groupID,name&lang=en", userAgent, func(b []byte) error {
		var t struct {
			Type  int32  `json:"typeID"`
			Group int32  `json:"groupID"`
			Name  string `json:"name"`
		}
		if err := json.Unmarshal(b, &t); err != nil {
			return err
		}
		sde.Types[t.Type] = TypeInfo{Group: t.Group, Category: groups[t.Group], Name: t.Name}
		return nil
	})
	if err != nil {
		return nil, err
	}
	err = lines(ctx, client, base+"/v1/tables/blueprints?fields=blueprintTypeID,activities", userAgent, func(b []byte) error {
		var bp struct {
			Activities struct {
				Manufacturing struct {
					Materials []struct {
						Type     int32 `json:"typeID"`
						Quantity int64 `json:"quantity"`
					} `json:"materials"`
					Products []struct {
						Type     int32 `json:"typeID"`
						Quantity int64 `json:"quantity"`
					} `json:"products"`
				} `json:"manufacturing"`
			} `json:"activities"`
		}
		if err := json.Unmarshal(b, &bp); err != nil {
			return err
		}
		m := bp.Activities.Manufacturing
		if len(m.Products) == 0 || len(m.Materials) == 0 {
			return nil
		}
		mats := map[int32]int64{}
		for _, mat := range m.Materials {
			mats[mat.Type] = max(1, int64(math.Ceil(0.9*float64(mat.Quantity))))
		}
		sde.Blueprints[m.Products[0].Type] = Blueprint{Quantity: max(1, m.Products[0].Quantity), Materials: mats}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sde.Dogma = map[int32]Dogma{}
	err = lines(ctx, client, base+"/v1/tables/typeDogma?fields=typeID,dogmaAttributes", userAgent, func(b []byte) error {
		var td struct {
			Type  int32 `json:"typeID"`
			Attrs []struct {
				ID    int32   `json:"attributeID"`
				Value float64 `json:"value"`
			} `json:"dogmaAttributes"`
		}
		if err := json.Unmarshal(b, &td); err != nil {
			return err
		}
		var d Dogma
		keep := false
		for _, a := range td.Attrs {
			switch a.ID {
			case 633:
				d.MetaLevel, keep = a.Value, true
			case 1211:
				d.Heat, keep = true, true
			case 1547:
				d.RigSize, keep = a.Value, true
			}
		}
		if keep {
			sde.Dogma[td.Type] = d
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(sde.Types) == 0 {
		return nil, fmt.Errorf("zkbvalue: %s has no types", base)
	}
	return sde, nil
}

// lines calls fn with each line of a JSON Lines answer.
func lines(ctx context.Context, client *http.Client, url, userAgent string, fn func([]byte) error) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("zkbvalue: SDE: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("zkbvalue: SDE %s: HTTP %d", url, resp.StatusCode)
	}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for sc.Scan() {
		if len(sc.Bytes()) == 0 {
			continue
		}
		if err := fn(sc.Bytes()); err != nil {
			return fmt.Errorf("zkbvalue: SDE %s: %w", url, err)
		}
	}
	return sc.Err()
}

// LoadTypeGroups reads every type's group from eve-sde-server: what the
// monthly statistics need to sum ship types into groups at read time.
func LoadTypeGroups(ctx context.Context, client *http.Client, baseURL, userAgent string) (map[int32]int32, error) {
	base := strings.TrimRight(baseURL, "/")
	out := map[int32]int32{}
	err := lines(ctx, client, base+"/v1/tables/types?fields=typeID,groupID", userAgent, func(b []byte) error {
		var t struct {
			Type  int32 `json:"typeID"`
			Group int32 `json:"groupID"`
		}
		if err := json.Unmarshal(b, &t); err != nil {
			return err
		}
		out[t.Type] = t.Group
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("zkbvalue: %s has no types", base)
	}
	return out, nil
}

// Geography is what the activity heatmap needs to sum solar systems into
// constellations and regions: the systems of each.
type Geography struct {
	Constellations map[int32][]int32
	Regions        map[int32][]int32
}

// LoadGeography reads every solar system's constellation and region from
// eve-sde-server (mapSolarSystems, three fields).
func LoadGeography(ctx context.Context, client *http.Client, baseURL, userAgent string) (*Geography, error) {
	base := strings.TrimRight(baseURL, "/")
	g := &Geography{Constellations: map[int32][]int32{}, Regions: map[int32][]int32{}}
	n := 0
	err := lines(ctx, client, base+"/v1/tables/mapSolarSystems?fields=solarSystemID,constellationID,regionID", userAgent, func(b []byte) error {
		var s struct {
			System        int32 `json:"solarSystemID"`
			Constellation int32 `json:"constellationID"`
			Region        int32 `json:"regionID"`
		}
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		g.Constellations[s.Constellation] = append(g.Constellations[s.Constellation], s.System)
		g.Regions[s.Region] = append(g.Regions[s.Region], s.System)
		n++
		return nil
	})
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, fmt.Errorf("zkbvalue: %s has no solar systems", base)
	}
	return g, nil
}
