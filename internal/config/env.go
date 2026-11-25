// Package config reads settings from environment variables.
package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Env reads typed environment variables and remembers the first error.
type Env struct {
	Err error
}

func (e *Env) fail(name, v string, err error) {
	if e.Err == nil {
		e.Err = fmt.Errorf("%s=%q: %w", name, v, err)
	}
}

// String returns the variable or def.
func (e *Env) String(name, def string) string {
	if v, ok := os.LookupEnv(name); ok {
		return v
	}
	return def
}

// Int returns the variable as an int or def.
func (e *Env) Int(name string, def int) int {
	v, ok := os.LookupEnv(name)
	if !ok {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		e.fail(name, v, err)
		return def
	}
	return n
}

// Bool returns the variable as a bool ("true", "false", "1", "0") or def.
func (e *Env) Bool(name string, def bool) bool {
	v, ok := os.LookupEnv(name)
	if !ok {
		return def
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		e.fail(name, v, err)
		return def
	}
	return b
}

// Float returns the variable as a float64 or def.
func (e *Env) Float(name string, def float64) float64 {
	v, ok := os.LookupEnv(name)
	if !ok {
		return def
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		e.fail(name, v, err)
		return def
	}
	return f
}

// Duration returns the variable as a time.Duration ("10s", "1h") or def.
func (e *Env) Duration(name string, def time.Duration) time.Duration {
	v, ok := os.LookupEnv(name)
	if !ok {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		e.fail(name, v, err)
		return def
	}
	return d
}

// Bytes returns the variable as a byte count ("512MiB", "1GB", "1048576")
// or def.
func (e *Env) Bytes(name string, def uint64) uint64 {
	v, ok := os.LookupEnv(name)
	if !ok {
		return def
	}
	n, err := ParseBytes(v)
	if err != nil {
		e.fail(name, v, err)
		return def
	}
	return n
}

// ParseBytes parses sizes such as "512MiB", "2GB", "64k" or "1048576".
func ParseBytes(s string) (uint64, error) {
	s = strings.TrimSpace(s)
	i := len(s)
	for i > 0 && (s[i-1] < '0' || s[i-1] > '9') {
		i--
	}
	num, unit := s[:i], strings.ToLower(strings.TrimSpace(s[i:]))
	n, err := strconv.ParseUint(num, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("bad size %q", s)
	}
	mult := map[string]uint64{
		"": 1, "b": 1,
		"k": 1 << 10, "kb": 1000, "kib": 1 << 10,
		"m": 1 << 20, "mb": 1000 * 1000, "mib": 1 << 20,
		"g": 1 << 30, "gb": 1000 * 1000 * 1000, "gib": 1 << 30,
	}[unit]
	if mult == 0 {
		return 0, fmt.Errorf("bad unit in %q", s)
	}
	return n * mult, nil
}
