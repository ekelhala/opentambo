//go:build integration

package integration

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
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

// TestAutostartBusyPortAndYamlCoexistence proves two failure-isolation
// claims on the real backend: a startup profile whose port is taken fails
// alone (keeping its preference) while the next profile still starts and
// serves; and — while the plans ship before the system-only YAML cutover —
// enabled YAML profiles still launch first, with a colliding saved profile
// retaining its preference.
func TestAutostartBusyPortAndYamlCoexistence(t *testing.T) {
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

	// YAML coexistence (this plan ships before the cutover): with a
	// configuration file whose enabled YAML profile collides with the saved
	// "healthy" profile on alias and port, the YAML profile wins the launch
	// and the saved profile keeps its preference for the next start.
	configDir := t.TempDir()
	configPath := filepath.Join(configDir, "config.yaml")
	yaml := fmt.Sprintf(`schema_version: 1
runtime:
  executable: %q
profiles:
  healthy:
    model: %q
    port: %d
    autostart: true
    context_size: 2048
    gpu_layers: 0
`, llama, modelRelPath, healthyPort)
	if err := os.WriteFile(configPath, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	m2.stop()

	m3 := startManagerWith(t, llama, dataDir, []string{"--config", configPath})
	waitForRunning(t, m3, "healthy")
	// Exactly one live "healthy" server exists: the collision spawned no
	// duplicate process.
	live := 0
	for _, item := range runList(m3.get("/api/state", http.StatusOK)) {
		if status, _ := item["status"].(string); status == "running" || status == "stopping" {
			if launch, _ := item["launch"].(map[string]any); launch["name"] == "healthy" {
				live++
			}
		}
	}
	if live != 1 {
		t.Fatalf("expected exactly one live colliding server, found %d", live)
	}
	m3.completion("healthy", "Reply with exactly one word.", nil)
	if p := profileByName(t, m3.get("/api/state", http.StatusOK), "healthy"); p == nil || p["autostart"] != true {
		t.Fatalf("collision with YAML must keep the saved preference: %v", p)
	}
}
