//go:build integration

package integration

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// startupProfiles extracts server_profiles from a /api/state response.
func startupProfiles(state map[string]any) []map[string]any {
	items, _ := state["server_profiles"].([]any)
	out := make([]map[string]any, 0, len(items))
	for _, item := range items {
		if profile, ok := item.(map[string]any); ok {
			out = append(out, profile)
		}
	}
	return out
}

func profileByName(t *testing.T, state map[string]any, name string) map[string]any {
	t.Helper()
	for _, profile := range startupProfiles(state) {
		if profile["name"] == name {
			return profile
		}
	}
	return nil
}

// waitHealthy waits for a specific run's child to report healthy.
func waitHealthy(t *testing.T, m *manager, id string) {
	t.Helper()
	deadline := time.Now().Add(120 * time.Second)
	for {
		health := m.get("/api/runs/"+id+"/health", http.StatusOK)
		if child, ok := health["response"].(map[string]any); ok && child["status"] == "ok" {
			return
		}
		if status, ok := health["status"].(string); ok && (status == "stopped" || status == "failed") {
			m.dumpLog()
			t.Fatalf("run %s settled unhealthy: %v", id, health)
		}
		if time.Now().After(deadline) {
			m.dumpLog()
			t.Fatalf("run %s never became healthy: last health %v", id, health)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func runningByName(state map[string]any, name string) map[string]any {
	for _, run := range runList(state) {
		launch, _ := run["launch"].(map[string]any)
		status, _ := run["status"].(string)
		if launch["name"] == name && (status == "running" || status == "stopping") {
			return run
		}
	}
	return nil
}

// waitForRunning polls until the named alias has a live run (autostart
// replay happens concurrently with the manager becoming healthy) and waits
// for that child to serve.
func waitForRunning(t *testing.T, m *manager, name string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(120 * time.Second)
	for {
		run := runningByName(m.get("/api/state", http.StatusOK), name)
		if run != nil {
			id, _ := run["id"].(string)
			waitHealthy(t, m, id)
			return run
		}
		if time.Now().After(deadline) {
			m.dumpLog()
			t.Fatalf("server %q never appeared", name)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// TestAutostartSurvivesManagerRestart is the end-to-end scenario from the
// web UI autostart plan: a model opted into "start when OpenTambo starts"
// comes back after a manager restart with the same API name and port, while
// unopted and disabled servers stay off. Disabling is a pure preference
// change that never relaunches the running child.
func TestAutostartSurvivesManagerRestart(t *testing.T) {
	llama := ensureLlamaServer(t)
	m := startManager(t, llama)

	keeperPort, err := freePort()
	if err != nil {
		t.Fatal(err)
	}
	ephemeralPort, err := freePort()
	if err != nil {
		t.Fatal(err)
	}
	droppedPort, err := freePort()
	if err != nil {
		t.Fatal(err)
	}

	keeper := m.launchRun("keeper", keeperPort, map[string]any{"autostart": true})
	m.launchRun("ephemeral", ephemeralPort, nil)
	dropped := m.launchRun("dropped", droppedPort, map[string]any{"autostart": true})

	keeperID, _ := keeper["id"].(string)
	droppedID, _ := dropped["id"]

	// Toggling the preference off must not stop or relaunch the child.
	profile := profileByName(t, m.get("/api/state", http.StatusOK), "dropped")
	if profile == nil {
		t.Fatal("opted-in launch created no saved profile")
	}
	updated := m.post("/api/server-profiles/"+profile["id"].(string)+"/autostart", `{"enabled":false}`, http.StatusOK)
	if updated["autostart"] != false {
		t.Fatalf("toggle response: %v", updated)
	}
	if still := runningByName(m.get("/api/state", http.StatusOK), "dropped"); still == nil || still["id"] != droppedID {
		t.Fatalf("disabling autostart stopped or relaunched the run: %v", still)
	}

	// Only the explicitly opted-in launches are saved as profiles.
	if profiles := startupProfiles(m.get("/api/state", http.StatusOK)); len(profiles) != 2 {
		t.Fatalf("saved profiles after three launches: %v", profiles)
	}

	dataDir := m.dataDir
	m.stop()

	// Restart the manager over the same data directory.
	m2 := startManagerWith(t, llama, dataDir, nil)
	restarted := waitForRunning(t, m2, "keeper")
	if restarted["id"] == keeperID {
		t.Fatal("restart adopted the historical run instead of spawning a fresh process")
	}
	launch, _ := restarted["launch"].(map[string]any)
	if launch["port"] != float64(keeperPort) {
		t.Fatalf("replayed on port %v, want %d", launch["port"], keeperPort)
	}
	// Give the non-opted servers a moment in case replay would start them.
	time.Sleep(2 * time.Second)
	state := m2.get("/api/state", http.StatusOK)
	if runningByName(state, "ephemeral") != nil {
		t.Fatal("a server that never opted in started on its own")
	}
	if runningByName(state, "dropped") != nil {
		t.Fatal("a server whose autostart was disabled came back")
	}
	// The gateway serves the replayed alias end to end.
	m2.completion("keeper", "Reply with exactly one word.", nil)

	// The saved preferences themselves survived the restart.
	state = m2.get("/api/state", http.StatusOK)
	if p := profileByName(t, state, "keeper"); p == nil || p["autostart"] != true {
		t.Fatalf("keeper preference lost: %v", p)
	}
	if p := profileByName(t, state, "dropped"); p == nil || p["autostart"] != false {
		t.Fatalf("dropped preference lost: %v", p)
	}
}

// TestAutostartBusyPortFailsAlone proves failure isolation on the real
// backend: a startup profile whose port is taken fails alone (keeping its
// preference) while the next profile still starts and serves.
func TestAutostartBusyPortFailsAlone(t *testing.T) {
	llama := ensureLlamaServer(t)
	m := startManager(t, llama)
	blockedPort, err := freePort()
	if err != nil {
		t.Fatal(err)
	}
	healthyPort, err := freePort()
	if err != nil {
		t.Fatal(err)
	}
	m.launchRun("blocked", blockedPort, map[string]any{"autostart": true})
	m.launchRun("healthy", healthyPort, map[string]any{"autostart": true})
	dataDir := m.dataDir
	m.stop()

	// Squat the blocked profile's port so its replay cannot bind.
	squatter, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", blockedPort))
	if err != nil {
		t.Fatal(err)
	}
	defer squatter.Close()

	m2 := startManagerWith(t, llama, dataDir, nil)
	if run := waitForRunning(t, m2, "healthy"); run == nil {
		t.Fatal("the busy-port failure blocked the healthy profile")
	}
	// The blocked profile spawns but its child cannot bind; it must settle
	// failed or stopped while keeping the startup preference.
	deadline := time.Now().Add(120 * time.Second)
	for {
		state := m2.get("/api/state", http.StatusOK)
		if runningByName(state, "blocked") == nil {
			settled := false
			for _, run := range runList(state) {
				launch, _ := run["launch"].(map[string]any)
				status, _ := run["status"].(string)
				if launch["name"] == "blocked" && (status == "failed" || status == "stopped") {
					settled = true
				}
			}
			if settled {
				break
			}
		}
		if time.Now().After(deadline) {
			m2.dumpLog()
			t.Fatalf("blocked profile never settled as a failure: %v", state["runs"])
		}
		time.Sleep(250 * time.Millisecond)
	}
	if p := profileByName(t, m2.get("/api/state", http.StatusOK), "blocked"); p == nil || p["autostart"] != true {
		t.Fatalf("a failed startup must keep the preference: %v", p)
	}
}

// TestLegacyYamlProfilesRejectedThenMigrated is the end-to-end system-only
// YAML cutover on the real backend: normal entry points refuse a
// configuration that still carries a profiles block and name the migration
// command; the preview writes nothing; the import lands in the data
// directory; after the profiles section is removed and the manager restarts,
// the opted-in legacy server starts exactly once on its original alias and
// port and serves, the un-checked one stays off, and a rerun of the import
// duplicates or resurrects nothing.
func TestLegacyYamlProfilesRejectedThenMigrated(t *testing.T) {
	llama := ensureLlamaServer(t)
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data")
	configPath := filepath.Join(dir, "config.yaml")
	legacyPort, err := freePort()
	if err != nil {
		t.Fatal(err)
	}
	quietPort, err := freePort()
	if err != nil {
		t.Fatal(err)
	}
	writeConfig := func(body string) {
		t.Helper()
		if err := os.WriteFile(configPath, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	systemOnly := fmt.Sprintf(`schema_version: 1
runtime:
  executable: %q
paths:
  data_dir: %q
`, llama, dataDir)
	writeConfig(systemOnly + fmt.Sprintf(`
profiles:
  legacy:
    model: %q
    port: %d
    autostart: true
    context_size: 2048
    gpu_layers: 0
  quiet:
    model: %q
    port: %d
`, modelRelPath, legacyPort, modelRelPath, quietPort))

	// Both normal entry points reject the legacy block with actionable
	// instructions instead of launching from it.
	if code, out := runInstrumentedCLI(t, "config", "check", "--config", configPath); code == 0 ||
		!strings.Contains(out, "migrate-profiles") || !strings.Contains(out, "legacy") {
		t.Fatalf("config check accepted a legacy profiles block: code=%d out=%s", code, out)
	}
	listenPort, err := freePort()
	if err != nil {
		t.Fatal(err)
	}
	code, out := runInstrumentedCLI(t,
		"-listen", fmt.Sprintf("127.0.0.1:%d", listenPort),
		"-models", sharedModels,
		"-llama-server", llama,
		"-data", dataDir,
		"--config", configPath)
	if code == 0 || !strings.Contains(out, "migrate-profiles") {
		t.Fatalf("serve accepted a legacy profiles block: code=%d out=%s", code, out)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "opentambo.db")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rejection must not touch the data directory: %v", err)
	}

	// Preview is the default, names both entries with their startup intent,
	// prints no environment values, and writes nothing.
	code, out = runInstrumentedCLI(t, "migrate-profiles", "--config", configPath)
	if code != 0 {
		t.Fatalf("preview exit %d: %s", code, out)
	}
	for _, want := range []string{"legacy", "quiet", "autostart=true", "autostart=false", "--import"} {
		if !strings.Contains(out, want) {
			t.Fatalf("preview output missing %q: %s", want, out)
		}
	}
	if _, err := os.Stat(filepath.Join(dataDir, "opentambo.db")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("preview created the database: %v", err)
	}

	// Apply the migration.
	code, out = runInstrumentedCLI(t, "migrate-profiles", "--config", configPath, "--import")
	if code != 0 || !strings.Contains(out, "imported 2") {
		t.Fatalf("import exit %d: %s", code, out)
	}
	// A rerun over the same legacy file is a no-op: everything is marked
	// already imported and nothing is written a second time.
	code, out = runInstrumentedCLI(t, "migrate-profiles", "--config", configPath, "--import")
	if code != 0 || !strings.Contains(out, "already imported") {
		t.Fatalf("rerun exit %d: %s", code, out)
	}
	// The operator finishes the cutover by deleting the retired section.
	writeConfig(systemOnly)

	// After the cutover the manager starts from the system-only file and
	// replays exactly the opted-in legacy server, once, on its original
	// alias and port.
	m := startManagerWith(t, llama, dataDir, []string{"--config", configPath})
	run := waitForRunning(t, m, "legacy")
	launch, _ := run["launch"].(map[string]any)
	if launch["port"] != float64(legacyPort) {
		t.Fatalf("imported server replayed on port %v, want %d", launch["port"], legacyPort)
	}
	live := 0
	for _, item := range runList(m.get("/api/state", http.StatusOK)) {
		itemLaunch, _ := item["launch"].(map[string]any)
		status, _ := item["status"].(string)
		if itemLaunch["name"] == "legacy" && (status == "running" || status == "stopping") {
			live++
		}
	}
	if live != 1 {
		t.Fatalf("the imported opt-in started %d times, want exactly 1", live)
	}
	time.Sleep(2 * time.Second)
	state := m.get("/api/state", http.StatusOK)
	if runningByName(state, "quiet") != nil {
		t.Fatal("a legacy profile without autostart started on its own")
	}
	m.completion("legacy", "Reply with exactly one word.", nil)
	if p := profileByName(t, state, "legacy"); p == nil || p["autostart"] != true {
		t.Fatalf("imported preference wrong: %v", p)
	}
	if profiles := startupProfiles(state); len(profiles) != 2 {
		t.Fatalf("saved profiles after import and rerun = %d, want exactly 2: %v", len(profiles), profiles)
	}
}
