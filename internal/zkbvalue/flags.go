package zkbvalue

import "math"

// Flags are zKillboard's points and flags of a killmail.
type Flags struct {
	Points int64
	NPC    bool
	Solo   bool
	Awox   bool
}

// Flags computes them as cron/3.queueProcess.php and Points::getKillPoints
// do (zKillboard commit f90a16e8).
func (s *SDE) Flags(k *Killmail) Flags {
	f := Flags{NPC: s.isNPC(k)}
	if f.NPC {
		f.Points = 1
		return f
	}
	f.Awox = s.isAwox(k)
	f.Solo = s.isSolo(k)
	f.Points = s.points(k)
	return f
}

// isNPC: a victim without a character in an NPC corporation, or no
// attacker who is a player or in a player corporation.
func (s *SDE) isNPC(k *Killmail) bool {
	if k.Victim.Character == 0 && k.Victim.Corporation > 1 && k.Victim.Corporation < 1999999 {
		return true
	}
	for _, a := range k.Attackers {
		if a.Character > 3999999 || a.Corporation > 1999999 {
			return false
		}
	}
	return true
}

// isAwox: the final blow came from the victim's own player corporation.
// Capsules and rookie ships do not count.
func (s *SDE) isAwox(k *Killmail) bool {
	g := s.Types[k.Victim.Ship].Group
	if g == 237 || g == 29 || k.Victim.Corporation <= 0 {
		return false
	}
	for _, a := range k.Attackers {
		if !a.FinalBlow || a.Corporation == 0 || a.Corporation <= 1999999 {
			continue
		}
		if a.Corporation == k.Victim.Corporation {
			return true
		}
	}
	return false
}

// isSolo: a ship (not a capsule, shuttle or rookie ship) killed by exactly
// one player, with no structure on the killmail.
func (s *SDE) isSolo(k *Killmail) bool {
	vg := s.Types[k.Victim.Ship].Group
	if vg == 29 || vg == 31 || vg == 237 {
		return false
	}
	if s.category(k.Victim.Ship) != 6 {
		return false
	}
	players := 0
	for _, a := range k.Attackers {
		if a.Character > 3999999 {
			players++
		}
		if players > 1 {
			return false
		}
		if s.category(a.Ship) == 65 {
			return false
		}
	}
	return players == 1
}

func (s *SDE) category(typeID int32) int32 {
	if typeID == 0 {
		return 0
	}
	return s.Types[typeID].Category
}

// rigSize is Points::getRigSize: 2 for strategic cruisers, else the
// type's rig size attribute, at least 1.
func (s *SDE) rigSize(typeID int32) float64 {
	if typeID != 0 && s.Types[typeID].Group == 963 {
		return 2
	}
	if d, ok := s.Dogma[typeID]; ok && d.RigSize != 0 {
		return math.Max(1, d.RigSize)
	}
	return 1
}

// points is Points::getKillPoints.
func (s *SDE) points(k *Killmail) int64 {
	victimRig := s.rigSize(k.Victim.Ship)
	base := math.Pow(5, victimRig)
	points := base
	var danger float64
	for _, it := range k.Victim.Items {
		info := s.Types[it.Type]
		if info.Category != 7 {
			continue
		}
		slot := flagLocation(it.Flag)
		if slot == 11 || slot == 12 || slot == 13 || slot == 3772 || (k.ID < 23970577 && it.Flag == 0) {
			qty := float64(it.Destroyed + it.Dropped)
			d := s.Dogma[it.Type]
			meta := 1 + math.Floor(d.MetaLevel/2)
			if d.Heat {
				danger += qty * meta
			}
			if info.Group == 645 { // drone damage modules
				danger += qty * meta
			}
			if info.Group == 54 { // mining lasers
				danger -= qty * meta
			}
		}
	}
	points += danger
	points *= math.Max(0.01, math.Min(1, danger/4))

	players := 0
	for _, a := range k.Attackers {
		if a.Character > 0 {
			players++
		}
	}
	n := float64(players)
	points /= math.Max(1, n*math.Max(1, n/2))

	var size float64
	hasChar := false
	for _, a := range k.Attackers {
		hasChar = hasChar || a.Character > 0
		if s.category(a.Ship) == 65 {
			return 1 // a structure on the killmail
		}
		if a.Ship != 0 && s.Types[a.Ship].Group == 29 {
			size += math.Pow(5, victimRig+1)
		} else {
			size += math.Pow(5, s.rigSize(a.Ship))
		}
	}
	if !hasChar {
		return 1
	}
	avg := math.Max(1, size/n)
	modifier := math.Min(1.2, math.Max(0.5, base/avg))
	return max(1, int64(math.Floor(points*modifier)))
}
