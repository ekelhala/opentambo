package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/ekelhala/opentambo/internal/config"
	"github.com/ekelhala/opentambo/internal/desk/api"
	"github.com/ekelhala/opentambo/internal/desk/store"
)

// runMigrateProfiles is the one-time cutover from the legacy YAML profiles
// block to web-managed saved server profiles. It runs while OpenTambo is
// stopped, against the old configuration and a target data directory, and
// the configuration file itself is never modified. Preview is the default;
// --import applies the selected definitions in a single transaction and
// records a durable import marker, so reruns can never restore profiles
// deleted since or overwrite edits made in the panel.
func runMigrateProfiles(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("migrate-profiles", flag.ContinueOnError)
	cfgPath := fs.String("config", "", "legacy YAML configuration containing the profiles block (required)")
	dataDir := fs.String("data", "", "target data directory (default: paths.data_dir from the configuration)")
	preview := fs.Bool("preview", false, "preview the migration (the default; nothing is written)")
	doImport := fs.Bool("import", false, "apply the import in one transaction")
	only := fs.String("only", "", "comma-separated profile names to migrate (default: every entry in the file)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *preview && *doImport {
		return errors.New("--preview and --import are mutually exclusive; the default is preview")
	}
	if *cfgPath == "" {
		return errors.New("--config is required: the legacy configuration file holds the profiles block to migrate")
	}
	legacy, err := loadLegacyProfiles(*cfgPath)
	if err != nil {
		return err
	}
	if len(legacy.profiles) == 0 {
		_, _ = fmt.Fprintf(stdout, "%s has no profiles block: nothing to migrate\n", *cfgPath)
		return nil
	}
	target := *dataDir
	if target == "" {
		target = legacy.dataDir
	}
	names, err := selectedNames(legacy.profiles, *only)
	if err != nil {
		return err
	}
	if *doImport {
		return importLegacyProfiles(stdout, target, legacy.profiles, names)
	}
	return previewLegacyProfiles(stdout, target, legacy.profiles, names)
}

// legacyConfig is the parsed legacy file: resolved profiles plus the raw
// per-profile environment declarations, which are saved as declared so
// host-wide environment changes keep reaching imported profiles.
type legacyConfig struct {
	dataDir  string
	profiles map[string]legacyProfile
}

type legacyProfile struct {
	effective config.EffectiveProfile
	env       map[string]string
}

// loadLegacyProfiles reads the old file through the legacy parser (the one
// place it is still used) and pairs each resolved profile with the raw
// environment it declared.
func loadLegacyProfiles(path string) (*legacyConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("configuration file %s: %w", path, err)
	}
	cfg, err := config.Parse(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	dir := filepath.Dir(path)
	eff, err := cfg.Resolve(dir)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	out := &legacyConfig{dataDir: eff.DataDir, profiles: map[string]legacyProfile{}}
	for name, p := range eff.Profiles {
		raw := config.Profile{}
		if cfg.Profiles != nil {
			raw = cfg.Profiles[name]
		}
		out.profiles[name] = legacyProfile{effective: p, env: raw.Env}
	}
	return out, nil
}

func selectedNames(profiles map[string]legacyProfile, only string) ([]string, error) {
	all := make([]string, 0, len(profiles))
	for name := range profiles {
		all = append(all, name)
	}
	sort.Strings(all)
	if strings.TrimSpace(only) == "" {
		return all, nil
	}
	want := strings.Split(only, ",")
	selected := make([]string, 0, len(want))
	inFile := make(map[string]bool, len(all))
	for _, n := range all {
		inFile[n] = true
	}
	for _, n := range want {
		n = strings.TrimSpace(n)
		if n == "" {
			continue
		}
		if !inFile[n] {
			return nil, fmt.Errorf("no profiles.%s in the configuration file (available: %s)", n, strings.Join(all, ", "))
		}
		selected = append(selected, n)
	}
	if len(selected) == 0 {
		return nil, fmt.Errorf("--only lists no usable names (available: %s)", strings.Join(all, ", "))
	}
	return selected, nil
}

// migratedRow converts one legacy profile into a saved server profile. The
// document carries the resolved launch (context, GPU layers and args are
// the effective values, args replaced rather than appended) with
// defaults_mode absolute so replay launches it exactly as legacy did; the
// environment keeps only the keys the profile itself declared. The
// conversion mirrors the legacy launch pipeline so behavior is preserved,
// including explicit zeros and the full prompt-cache policy.
func migratedRow(p legacyProfile, now time.Time) store.ServerProfile {
	ep := p.effective
	spec := api.Launch{
		Name: ep.Name, Model: ep.Model, Port: ep.Port,
		Context: ep.Context, GPULayers: ep.GPULayers,
		Args: append([]string{}, ep.Args...),
		Env:  copyEnvValues(p.env),
	}
	if ep.Cache.Enabled {
		spec.PromptCache = &api.PromptCache{
			Enabled:        true,
			MaxBytes:       ep.Cache.MaxNamespace,
			MaxEntryBytes:  ep.Cache.MaxEntry,
			TTLSeconds:     ep.Cache.TTLSec,
			MinReuseTokens: int(ep.Cache.MinReuseTokens),
		}
	}
	// A Launch document is strings, numbers and a string map: encoding it
	// cannot fail, so the marshal error is structurally ignored.
	encoded, _ := json.Marshal(spec)
	return store.ServerProfile{
		ID: newProfileID(), APIName: ep.Name, Model: ep.Model,
		SpecJSON: string(encoded), Autostart: ep.Autostart, Mode: store.ModeAbsolute,
		Created: now, Updated: now,
	}
}

func copyEnvValues(src map[string]string) map[string]string {
	out := make(map[string]string, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

func newProfileID() string {
	b := make([]byte, 12)
	// Since Go 1.24 crypto/rand.Read never returns an error: a failing
	// platform source panics internally before this call could observe one.
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func previewLegacyProfiles(stdout io.Writer, target string, profiles map[string]legacyProfile, names []string) error {
	imported, claimed, err := migrationState(target)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(stdout, "profiles block in the configuration: %d entries selected for migration\n", len(names))
	_, _ = fmt.Fprintf(stdout, "target data directory: %s\n", target)
	for _, name := range names {
		p := profiles[name].effective
		status := "import     "
		switch {
		case imported[name]:
			status = "rerun-skip "
		case claimed[name]:
			status = "conflict   "
		}
		// Environment values are never printed, only the names migrate.
		_, _ = fmt.Fprintf(stdout, "  %s %s  model=%s port=%d autostart=%t\n", status, name, p.Model, p.Port, p.Autostart)
	}
	_, _ = fmt.Fprintf(stdout, "nothing written: review the list, then re-run with --import\n")
	return nil
}

func importLegacyProfiles(stdout io.Writer, target string, profiles map[string]legacyProfile, names []string) error {
	db, err := store.Open(filepath.Join(target, "opentambo.db"))
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	if err = store.Migrate(db); err != nil {
		return err
	}
	now := time.Now().UTC()
	rows := make([]store.ServerProfile, 0, len(names))
	byName := map[string]store.ServerProfile{}
	for _, name := range names {
		row := migratedRow(profiles[name], now)
		rows = append(rows, row)
		byName[name] = row
	}
	summary, err := store.ImportServerProfiles(db, rows)
	if err != nil {
		return err
	}
	for _, name := range names {
		switch {
		case contains(summary.Imported, name):
			_, _ = fmt.Fprintf(stdout, "  imported  %s (autostart=%t)\n", name, byName[name].Autostart)
		case contains(summary.SkippedAlreadyImported, name):
			_, _ = fmt.Fprintf(stdout, "  skipped   %s: already imported earlier — the saved profile in the panel is kept as is\n", name)
		case contains(summary.SkippedConflicts, name):
			_, _ = fmt.Fprintf(stdout, "  skipped   %s: a saved server profile already uses that name — edit or delete it first\n", name)
		}
	}
	_, _ = fmt.Fprintf(stdout, "imported %d, skipped %d (already imported %d, name conflicts %d)\n",
		len(summary.Imported), len(summary.SkippedAlreadyImported)+len(summary.SkippedConflicts),
		len(summary.SkippedAlreadyImported), len(summary.SkippedConflicts))
	_, _ = fmt.Fprintf(stdout, "next: delete the profiles block from %s (the file is left untouched here), verify with \"opentambo config check\", then start OpenTambo\n", target)
	return nil
}

// migrationState reads the durable import marker and the names currently
// claimed by saved profiles. A data directory that does not exist yet has
// neither: everything is new and nothing conflicts.
func migrationState(target string) (imported, claimed map[string]bool, err error) {
	imported, claimed = map[string]bool{}, map[string]bool{}
	dbPath := filepath.Join(target, "opentambo.db")
	if _, statErr := os.Stat(dbPath); errors.Is(statErr, os.ErrNotExist) {
		return imported, claimed, nil
	}
	db, err := store.Open(dbPath)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = db.Close() }()
	if err = store.Migrate(db); err != nil {
		return nil, nil, err
	}
	names, err := store.ServerProfileImportMarker(db)
	if err != nil {
		return nil, nil, err
	}
	for _, n := range names {
		imported[n] = true
	}
	profiles, err := store.ServerProfiles(db)
	if err != nil {
		return nil, nil, err
	}
	for _, p := range profiles {
		claimed[p.APIName] = true
	}
	return imported, claimed, nil
}

func contains(list []string, v string) bool {
	for _, item := range list {
		if item == v {
			return true
		}
	}
	return false
}
