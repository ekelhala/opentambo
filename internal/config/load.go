package config

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// SystemPath is the standard operator configuration file used by the
// system-wide service installation (#16).
const SystemPath = "/etc/opentambo/config.yaml"

// Discovery selects the configuration file, in order: an explicit
// --config path, the OPENTAMBO_CONFIG environment variable, then the
// standard system path when that file exists. A missing implicit default
// keeps manual flag-based operation working; an explicitly selected
// missing file is an error.
type Discovery struct {
	ConfigFlag string // from --config
	Env        func(string) string
	// SystemPath is overridable so tests can stage a standard layout.
	SystemPath string
}

// Selected reports the chosen file path and whether selection was explicit
// (flag or environment). ok is false when no file applies (manual mode).
func (d Discovery) Selected() (string, bool) {
	getenv := d.Env
	if getenv == nil {
		getenv = os.Getenv
	}
	sys := d.SystemPath
	if sys == "" {
		sys = SystemPath
	}
	if d.ConfigFlag != "" {
		return d.ConfigFlag, true
	}
	if env := getenv("OPENTAMBO_CONFIG"); env != "" {
		return env, true
	}
	if _, err := os.Stat(sys); err == nil {
		return sys, false
	}
	return "", false
}

// Load selects, reads, parses and resolves the configuration. When no file
// applies it returns (nil, nil): the caller proceeds with flags and
// built-in defaults. Explicit files that are missing or unreadable are
// reported as errors.
func (d Discovery) Load() (*Effective, error) {
	path, _ := d.Selected()
	if path == "" {
		return nil, nil
	}
	return LoadFile(path)
}

// LoadFile reads, parses and resolves one configuration file. The
// web-managed server profiles cutover removed YAML profiles as a valid
// configuration source for normal entry points: a profiles block is
// rejected with an actionable migration message. Commands that operate on
// legacy files — "opentambo migrate-profiles" — go through
// LoadFileWithProfiles instead.
func LoadFile(path string) (*Effective, error) {
	eff, err := LoadFileWithProfiles(path)
	if err != nil {
		return nil, err
	}
	if len(eff.Profiles) > 0 {
		return nil, LegacyProfilesError(path, eff.Profiles)
	}
	return eff, nil
}

// LoadFileWithProfiles reads, parses and resolves one configuration file
// keeping its legacy profiles section. It is the migration command's reuse
// point for the legacy profile parser and must never be wired into normal
// serving or validation.
func LoadFileWithProfiles(path string) (*Effective, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("configuration file %s: %w", path, err)
	}
	cfg, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	eff, err := cfg.Resolve(filepath.Dir(path))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	eff.Path = filepath.Clean(path)
	return eff, nil
}

// LegacyProfilesError names the profiles that must move to saved
// server-profile records and the exact command that imports them. It never
// echoes profile environment values.
func LegacyProfilesError(path string, profiles map[string]EffectiveProfile) error {
	names := make([]string, 0, len(profiles))
	for name := range profiles {
		names = append(names, name)
	}
	sort.Strings(names)
	return fmt.Errorf("%s: the profiles block is no longer supported: server definitions now live in web-managed saved profiles\n"+
		"  migrate them while OpenTambo is stopped: opentambo migrate-profiles --config %s --preview\n"+
		"  then delete the profiles block (profiles: %s) and re-run: opentambo config check",
		path, path, strings.Join(names, ", "))
}
