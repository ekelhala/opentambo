package main

// The one-time cutover from the legacy YAML profiles block to web-managed
// saved server profiles: preview-first, transactional import with a durable
// marker, conflicts skipped without touching saved profiles, and legacy
// launch semantics preserved (args replaced, explicit zeros kept, raw env
// declarations kept, advanced cache policy carried over).

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ekelhala/opentambo/internal/desk/api"
	"github.com/ekelhala/opentambo/internal/desk/store"
)

func stageLegacyConfig(t *testing.T) (path, dataDir string) {
	t.Helper()
	dir := t.TempDir()
	body := yamlWith("127.0.0.1:8123", dir) + `
runtime:
  executable: /bin/true
launch_defaults:
  args: ['--flash-attn']
  env:
    HOST_DEFAULT: 'host-secret-value'
profiles:
  chat:
    model: unsloth/smol.gguf
    port: 8124
    autostart: true
    context_size: 4096
    gpu_layers: 0
    args: ['--temp', '0.2']
    env:
      PROFILE_TOKEN: 'profile-secret-value'
    prompt_cache:
      enabled: true
      ttl: '336h'
  plain:
    model: other.gguf
    port: 8125
`
	return stageConfig(t, body), filepath.Join(dir, "data")
}

func openProfiles(t *testing.T, dataDir string) []store.ServerProfile {
	t.Helper()
	db, err := store.Open(filepath.Join(dataDir, "opentambo.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := store.Migrate(db); err != nil {
		t.Fatal(err)
	}
	rows, err := store.ServerProfiles(db)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func profileByAPIName(rows []store.ServerProfile, name string) (store.ServerProfile, bool) {
	for _, row := range rows {
		if row.APIName == name {
			return row, true
		}
	}
	return store.ServerProfile{}, false
}

func launchDoc(t *testing.T, row store.ServerProfile) api.Launch {
	t.Helper()
	var spec api.Launch
	if err := json.Unmarshal([]byte(row.SpecJSON), &spec); err != nil {
		t.Fatal(err)
	}
	return spec
}

func TestMigrateProfilesPreviewWritesNothing(t *testing.T) {
	path, dataDir := stageLegacyConfig(t)
	var out bytes.Buffer
	if err := runMigrateProfiles([]string{"--config", path}, &out); err != nil {
		t.Fatal(err)
	}
	report := out.String()
	for _, want := range []string{"chat", "plain", "model=unsloth/smol.gguf", "port=8124", "autostart=true", "autostart=false", "--import"} {
		if !strings.Contains(report, want) {
			t.Fatalf("preview missing %q:\n%s", want, report)
		}
	}
	// Environment values are never printed, from either level.
	for _, secret := range []string{"profile-secret-value", "host-secret-value"} {
		if strings.Contains(report, secret) {
			t.Fatalf("preview leaked environment value %q:\n%s", secret, report)
		}
	}
	if _, err := os.Stat(filepath.Join(dataDir, "opentambo.db")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("preview must not create the database: %v", err)
	}
}

func TestMigrateProfilesImportPreservesLegacyBehavior(t *testing.T) {
	path, dataDir := stageLegacyConfig(t)
	var out bytes.Buffer
	if err := runMigrateProfiles([]string{"--config", path, "--import"}, &out); err != nil {
		t.Fatal(err)
	}
	report := out.String()
	if !strings.Contains(report, "imported 2") || !strings.Contains(report, "imported  chat") {
		t.Fatalf("import report = %s", report)
	}
	for _, secret := range []string{"profile-secret-value", "host-secret-value"} {
		if strings.Contains(report, secret) {
			t.Fatalf("import leaked environment value %q:\n%s", secret, report)
		}
	}
	rows := openProfiles(t, dataDir)
	if len(rows) != 2 {
		t.Fatalf("imported rows = %+v", rows)
	}

	chat, ok := profileByAPIName(rows, "chat")
	if !ok {
		t.Fatalf("chat missing: %+v", rows)
	}
	if chat.Mode != store.ModeAbsolute || !chat.Autostart || chat.Model != "unsloth/smol.gguf" {
		t.Fatalf("chat row = %+v", chat)
	}
	chatSpec := launchDoc(t, chat)
	// Args replace, never append: the declared list wins without the
	// host-wide launch_defaults.args in front of it.
	if strings.Join(chatSpec.Args, " ") != "--temp 0.2" {
		t.Fatalf("chat args = %v", chatSpec.Args)
	}
	// The document keeps only the profile's own environment declarations;
	// host-wide env still layers underneath at launch time.
	if len(chatSpec.Env) != 1 || chatSpec.Env["PROFILE_TOKEN"] != "profile-secret-value" {
		t.Fatalf("chat env = %v", chatSpec.Env)
	}
	if chatSpec.Context != 4096 || chatSpec.GPULayers != 0 || chatSpec.Port != 8124 {
		t.Fatalf("chat scalars (explicit zeros kept) = %+v", chatSpec)
	}
	if chatSpec.PromptCache == nil || !chatSpec.PromptCache.Enabled ||
		chatSpec.PromptCache.TTLSeconds != 336*3600 || chatSpec.PromptCache.MaxBytes != 4<<30 {
		t.Fatalf("chat cache policy = %+v", chatSpec.PromptCache)
	}

	plain, ok := profileByAPIName(rows, "plain")
	if !ok || plain.Autostart {
		t.Fatalf("plain row = %+v (found %v)", plain, ok)
	}
	plainSpec := launchDoc(t, plain)
	// Omitted args inherit the host list at import time; omitted scalars
	// resolve to the configured defaults.
	if strings.Join(plainSpec.Args, " ") != "--flash-attn" {
		t.Fatalf("plain args = %v", plainSpec.Args)
	}
	if plainSpec.Context != 8192 || plainSpec.GPULayers != 99 || len(plainSpec.Env) != 0 || plainSpec.PromptCache != nil {
		t.Fatalf("plain resolved defaults = %+v", plainSpec)
	}

	marker, err := readMarker(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(marker) != 2 || marker[0] != "chat" || marker[1] != "plain" {
		t.Fatalf("marker = %v", marker)
	}
}

func readMarker(dataDir string) ([]string, error) {
	db, err := store.Open(filepath.Join(dataDir, "opentambo.db"))
	if err != nil {
		return nil, err
	}
	defer func() { _ = db.Close() }()
	if err := store.Migrate(db); err != nil {
		return nil, err
	}
	return store.ServerProfileImportMarker(db)
}

func TestMigrateProfilesRerunsCannotRestoreOrOverwrite(t *testing.T) {
	path, dataDir := stageLegacyConfig(t)
	if err := runMigrateProfiles([]string{"--config", path, "--import"}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	// The operator deletes "chat" and moves "plain" to another port in the
	// panel between the two runs.
	db, err := store.Open(filepath.Join(dataDir, "opentambo.db"))
	if err != nil {
		t.Fatal(err)
	}
	rows, err := store.ServerProfiles(db)
	if err != nil {
		t.Fatal(err)
	}
	plainRow := rows[0]
	if plainRow.APIName != "plain" {
		plainRow = rows[1]
	}
	chat := rows[0]
	if chat.APIName == "plain" {
		chat = rows[1]
	}
	if _, err := store.DeleteServerProfile(db, chat.ID); err != nil {
		t.Fatal(err)
	}
	edited := plainRow
	edited.SpecJSON = strings.Replace(edited.SpecJSON, `"port":8125`, `"port":9125`, 1)
	edited.Updated = time.Now().UTC()
	if err := store.SaveServerProfile(db, edited); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	var out bytes.Buffer
	if err := runMigrateProfiles([]string{"--config", path, "--import"}, &out); err != nil {
		t.Fatal(err)
	}
	report := out.String()
	if !strings.Contains(report, "already imported") || strings.Contains(report, "imported  chat") || strings.Contains(report, "imported  plain") {
		t.Fatalf("rerun report = %s", report)
	}
	after := openProfiles(t, dataDir)
	if len(after) != 1 {
		t.Fatalf("rerun restored a deleted profile: %+v", after)
	}
	if got := launchDoc(t, after[0]); got.Port != 9125 {
		t.Fatalf("rerun overwrote the panel edit: %+v", got)
	}
}

func TestMigrateProfilesConflictsAreSkippedAndReclaimable(t *testing.T) {
	path, dataDir := stageLegacyConfig(t)
	// A panel-created profile already claims the legacy name "chat".
	db, err := store.Open(filepath.Join(dataDir, "opentambo.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(db); err != nil {
		t.Fatal(err)
	}
	claimed := store.ServerProfile{
		ID: "panel1", APIName: "chat", Model: "other.gguf",
		SpecJSON:  `{"name":"chat","model":"other.gguf","context":2048,"gpu_layers":1,"port":9999,"args":[],"env":{}}`,
		Autostart: false, Mode: store.ModeInherit,
		Created: time.Now().UTC(), Updated: time.Now().UTC(),
	}
	if err := store.SaveServerProfile(db, claimed); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	var out bytes.Buffer
	if err := runMigrateProfiles([]string{"--config", path, "--import"}, &out); err != nil {
		t.Fatal(err)
	}
	report := out.String()
	if !strings.Contains(report, "skipped   chat") || !strings.Contains(report, "already uses that name") {
		t.Fatalf("conflict feedback = %s", report)
	}
	rows := openProfiles(t, dataDir)
	if len(rows) != 2 {
		t.Fatalf("rows = %+v", rows)
	}
	kept, _ := profileByAPIName(rows, "chat")
	if got := launchDoc(t, kept); got.Port != 9999 {
		t.Fatalf("import overwrote the claimed profile: %+v", got)
	}
	// The skip does not poison the marker: once the panel releases the
	// name, a later run imports the legacy definition.
	db, err = store.Open(filepath.Join(dataDir, "opentambo.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.DeleteServerProfile(db, "panel1"); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	if err := runMigrateProfiles([]string{"--config", path, "--import"}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	rows = openProfiles(t, dataDir)
	imported, ok := profileByAPIName(rows, "chat")
	if !ok || imported.Mode != store.ModeAbsolute {
		t.Fatalf("released name was not imported later: %+v %v", imported, ok)
	}
}

func TestMigrateProfilesOnlyAndUsageErrors(t *testing.T) {
	path, dataDir := stageLegacyConfig(t)
	if err := runMigrateProfiles([]string{"--config", path, "--import", "--only", "plain"}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	rows := openProfiles(t, dataDir)
	if len(rows) != 1 || rows[0].APIName != "plain" {
		t.Fatalf("--only must import exactly the selection: %+v", rows)
	}
	// A second run with the full selection now imports only the rest.
	if err := runMigrateProfiles([]string{"--config", path, "--import"}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if rows := openProfiles(t, dataDir); len(rows) != 2 {
		t.Fatalf("the unselected entry was not imported later: %+v", rows)
	}

	cases := map[string][]string{
		"missing --config":       {},
		"unknown name in --only": {"--config", path, "--only", "nope"},
		"preview with import":    {"--config", path, "--preview", "--import"},
		"no usable --only names": {"--config", path, "--only", " , "},
	}
	for name, args := range cases {
		if err := runMigrateProfiles(args, &bytes.Buffer{}); err == nil {
			t.Fatalf("%s must be rejected", name)
		}
	}
}

func TestMigrateProfilesNoProfilesBlockIsANoOp(t *testing.T) {
	path := stageConfig(t, yamlWith("127.0.0.1:8123", t.TempDir()))
	var out bytes.Buffer
	if err := runMigrateProfiles([]string{"--config", path}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "nothing to migrate") {
		t.Fatalf("report = %s", out.String())
	}
}

func TestMigrateProfilesDispatchedAsSubcommand(t *testing.T) {
	path := stageConfig(t, yamlWith("127.0.0.1:8123", t.TempDir()))
	handled, err := lifecycleCommand([]string{"migrate-profiles", "--config", path}, &bytes.Buffer{})
	if !handled || err != nil {
		t.Fatalf("migrate-profiles dispatch: handled=%v err=%v", handled, err)
	}
}

func TestMigrateProfilesReportsUnusableInputs(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"unknown flag", []string{"--nonsense"}, "flag provided but not defined"},
		{"missing file", []string{"--config", filepath.Join(t.TempDir(), "absent.yaml")}, "configuration file"},
		{"broken yaml", []string{"--config", stageConfig(t, "runtime:\n  executable: [\n")}, ""},
		{"unresolvable configuration", []string{"--config", stageConfig(t,
			yamlWith("127.0.0.1:8123", t.TempDir())+"prompt_cache:\n  max_total_size: '5 bananas'\n")}, "5 bananas"},
	}
	for _, c := range cases {
		err := runMigrateProfiles(c.args, &bytes.Buffer{})
		if err == nil || (c.want != "" && !strings.Contains(err.Error(), c.want)) {
			t.Fatalf("%s: err = %v", c.name, err)
		}
	}
}

func TestMigrateProfilesPreviewReflectsRerunsAndConflicts(t *testing.T) {
	path, dataDir := stageLegacyConfig(t)
	// The first import handles only "chat"; the panel then claims "plain"
	// for a different saved server.
	if err := runMigrateProfiles([]string{"--config", path, "--import", "--only", "chat"}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(filepath.Join(dataDir, "opentambo.db"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := store.SaveServerProfile(db, store.ServerProfile{
		ID: "panel1", APIName: "plain", Model: "panel.gguf",
		SpecJSON: `{"name":"plain","model":"panel.gguf","context":2048,"gpu_layers":0,"port":9001,"args":[],"env":{}}`,
		Mode:     store.ModeInherit,
		Created:  now, Updated: now,
	}); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	var out bytes.Buffer
	if err := runMigrateProfiles([]string{"--config", path}, &out); err != nil {
		t.Fatal(err)
	}
	report := out.String()
	if !strings.Contains(report, "rerun-skip  chat") || !strings.Contains(report, "conflict    plain") {
		t.Fatalf("preview over an existing database = %s", report)
	}
	// The preview read the database and changed nothing.
	rows := openProfiles(t, dataDir)
	if len(rows) != 2 {
		t.Fatalf("preview changed the saved profiles: %+v", rows)
	}
	plain, _ := profileByAPIName(rows, "plain")
	if got := launchDoc(t, plain); got.Port != 9001 {
		t.Fatalf("preview overwrote the panel profile: %+v", got)
	}
}

func TestMigrateProfilesFailsOnDamagedDatabase(t *testing.T) {
	path, dataDir := stageLegacyConfig(t)
	if err := os.MkdirAll(dataDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "opentambo.db"), []byte("this is not a database"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := runMigrateProfiles([]string{"--config", path}, &bytes.Buffer{}); err == nil {
		t.Fatal("preview over a damaged database must fail instead of guessing a state")
	}
	if err := runMigrateProfiles([]string{"--config", path, "--import"}, &bytes.Buffer{}); err == nil {
		t.Fatal("import over a damaged database must fail")
	}
}

func TestMigrateProfilesRefusesDamagedBookkeeping(t *testing.T) {
	path, dataDir := stageLegacyConfig(t)
	db, err := store.Open(filepath.Join(dataDir, "opentambo.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(db); err != nil {
		t.Fatal(err)
	}
	if err := store.SetMeta(db, store.ProfilesImportMarkerKey, "not json"); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	// Both modes must refuse to proceed on a marker they cannot read,
	// never silently re-import over damaged bookkeeping.
	if err := runMigrateProfiles([]string{"--config", path}, &bytes.Buffer{}); err == nil ||
		!strings.Contains(err.Error(), "corrupt") {
		t.Fatalf("preview over a corrupt marker = %v", err)
	}
	if err := runMigrateProfiles([]string{"--config", path, "--import"}, &bytes.Buffer{}); err == nil {
		t.Fatal("import over a corrupt marker must fail")
	}

	// And on saved profiles the store cannot read.
	db, err = store.Open(filepath.Join(dataDir, "opentambo.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO server_profiles
		(id, api_name, model, spec_json, autostart, defaults_mode, created, updated)
		VALUES ('rot', 'rot', 'm.gguf', '{}', 0, 'inherit', 'garbage', '2026-01-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	if err := runMigrateProfiles([]string{"--config", path}, &bytes.Buffer{}); err == nil {
		t.Fatal("preview must fail when saved profiles are unreadable")
	}
}
