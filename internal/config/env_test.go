package config

import "testing"

func TestParseBytes(t *testing.T) {
	for in, want := range map[string]uint64{
		"1048576": 1 << 20,
		"512MiB":  512 << 20,
		"512Mi":   0,
		"2GB":     2e9,
		"64k":     64 << 10,
		"1 GiB":   1 << 30,
	} {
		got, err := ParseBytes(in)
		if want == 0 {
			if err == nil {
				t.Errorf("%q: expected error", in)
			}
			continue
		}
		if err != nil || got != want {
			t.Errorf("%q = %d, %v; want %d", in, got, err, want)
		}
	}
}
