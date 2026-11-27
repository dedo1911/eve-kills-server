package zkbvalue

// fixedPrice is Price::getFixedPrice: hand-set prices for rare ships and
// manipulated items, some changing on a date, then the group rules. km is
// compared as a string, as zKillboard does: a killmail time on the cut-off
// day ("2023-12-01T10:00:00") is already past "2023-12-01".
//
// Translated mechanically from classes/Price.php at zKillboard commit
// f90a16e8 (2026-11-26); zKillboard adds cases now and then.
func (p *Pricer) fixedPrice(typeID int32, info TypeInfo, km string, depth int) (float64, bool, error) {
	switch typeID {
	case 12478, 34559: // Khumaak, Conflux Element
		return 0.01, true, nil
	case 44265: // Victory Firework
		return 0.01, true, nil
	case 55511:
		return 30_000_000, true, nil
	case 34558, 34556, 34560, 36902, 34557, 44264: // 34559 is caught above, as in zKillboard
		return 0.01, true, nil
	case 88001:
		if km <= "2025-06-01" {
			return 10_000_000_000, true, nil
		}
		// zKillboard breaks out to the group rules
	case 87381, 42124: // Sarathiel
		return 45_000_000_000, true, nil
	case 42243: // Chemosh
		return 70_000_000_000, true, nil
	case 2834, 11375: // Utu, Freki
		return 80_000_000_000, true, nil
	case 3514: // Revenant
		if km <= "2023-12-01" {
			return 100_000_000_000, true, nil
		}
		return 250_000_000_000, true, nil
	case 3518, 32788, 32790, 11942, 33673: // Vangel, Cambion, Etana, Silver Magnate, Whiptail
		return 100_000_000_000, true, nil
	case 35779, 42246: // Imp, Caedes
		return 120_000_000_000, true, nil
	case 74141: // Geri
		if km < "2026-09-20" {
			return 120_000_000_000, true, nil
		}
		return 145_000_000_000, true, nil
	case 2836, 35781, 78414: // Adrestia, Fiend, Shapash
		return 150_000_000_000, true, nil
	case 60765: // Raiju
		if km < "2026-01-24" {
			return 150_000_000_000, true, nil
		}
		return 455_000_000_000, true, nil
	case 33397: // Chremoas
		return 200_000_000_000, true, nil
	case 42245: // Rabisu
		if km < "2025-12-19" {
			return 200_000_000_000, true, nil
		}
		return 875_000_000_000, true, nil
	case 45531: // Victor
		if km < "2026-03-22" {
			return 230_000_000_000, true, nil
		}
		return 700_000_000_000, true, nil
	case 48635: // Tiamat
		if km < "2025-12-20" {
			return 230_000_000_000, true, nil
		}
		return 600_000_000_000, true, nil
	case 60764: // Laelaps
		if km < "2025-11-26" {
			return 230_000_000_000, true, nil
		}
		return 800_000_000_000, true, nil
	case 85229: // Cobra
		return 250_000_000_000, true, nil
	case 97793: // Herald
		return 250_000_000_000, true, nil
	case 97904: // Penitence
		return 500_000_000_000, true, nil
	case 47512, 45647: // 'Moreau' Fortizar, Caiman
		return 60_000_000_000, true, nil
	case 89807: // Anhinga
		return 450_000_000_000, true, nil
	case 45649: // Komodo
		return 550_000_000_000, true, nil
	case 9860, 11019: // Polaris, Cockroach
		return 1_000_000_000_000, true, nil
	case 85236: // Python
		return 1_250_000_000_000, true, nil
	case 42241: // Molok
		if km <= "2019-07-01" {
			return 350_000_000_000, true, nil
		}
		return 650_000_000_000, true, nil
	case 45645: // Loggerhead
		if km < "2026-05-25" {
			return 35_000_000_000, true, nil
		}
		return 52_000_000_000, true, nil
	case 3516: // Malice
		if km < "2026-02-09" {
			return 80_000_000_000, true, nil
		}
		return 425_000_000_000, true, nil
	case 33675: // Chameleon
		if km < "2026-01-05" {
			return 150_000_000_000, true, nil
		}
		return 600_000_000_000, true, nil
	case 45530: // Virtuoso
		if km < "2025-07-24" {
			return 150_000_000_000, true, nil
		}
		return 400_000_000_000, true, nil
	case 48636: // Hydra
		if km < "2025-12-31" {
			return 150_000_000_000, true, nil
		}
		return 475_000_000_000, true, nil
	case 74316: // Bestla
		if km < "2024-11-24" {
			return 150_000_000_000, true, nil
		}
		return 235_000_000_000, true, nil
	case 85062: // Sidewinder
		if km < "2026-04-15" {
			return 200_000_000_000, true, nil
		}
		return 235_000_000_000, true, nil
	case 89808: // Skua
		if km < "2026-04-19" {
			return 230_000_000_000, true, nil
		}
		return 235_000_000_000, true, nil
	case 77726: // Cybele
		if km < "2026-04-15" {
			return 230_000_000_000, true, nil
		}
		return 330_000_000_000, true, nil
	case 42125: // Vendetta
		if km < "2026-03-09" {
			return 120_000_000_000, true, nil
		}
		return 235_000_000_000, true, nil
	case 78576: // Azariel (Angel Titan)
		if km < "2026-05-18" {
			return 750_000_000_000, true, nil
		}
		return 500_000_000_000, true, nil
	case 42126: // Vanquisher
		if km < "2025-11-06" {
			return 650_000_000_000, true, nil
		}
		return 700_000_000_000, true, nil
	case 33395: // Moracha
		if km < "2025-03-11" {
			return 500_000_000_000, true, nil
		}
		return 900_000_000_000, true, nil
	case 32209: // Mimir
		if km < "2023-11-02" {
			return 100_000_000_000, true, nil
		}
		return 320_000_000_000, true, nil
	case 11940: // Gold Magnate
		if km <= "2020-01-25" {
			return 500_000_000, true, nil
		}
		return 3_400_000_000_000, true, nil
	case 635, 11011, 25560: // Opux Luxury Yacht, Guardian-Vexor, Opux Dragoon Yacht
		return 500_000_000_000, true, nil
	case 13202, 11936, 11938, 26842: // Megathron Federate Issue, Apocalypse Imperial Issue, Armageddon Imperial Issue, Tempest Tribal Issue
		return 750_000_000_000, true, nil
	case 26840: // Raven State Issue
		return 2_500_000_000_000, true, nil
	case 47514: // 'Horizon' Fortizar
		return 60_000_000_000, true, nil
	case 42242: // Dagon
		return 60_000_000_000, true, nil
	}
	switch info.Group {
	case 30, 659: // Titans, Supercarriers
		v, err := p.buildPrice(typeID, km, depth)
		if err != nil {
			return 0, false, err
		}
		if v > 1 {
			return v, true, nil
		}
	case 29: // Capsules
		return 10_000, true, nil
	case 4513, 4759: // Mordunium, Griemeer
		return 200, true, nil
	}
	return 0, false, nil
}
