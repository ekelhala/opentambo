package desk

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ekelhala/opentambo/internal/config"
	"github.com/ekelhala/opentambo/internal/desk/api"
)

// Sleeping fake child: enough of a llama-server that the manager can start,
// supervise and stop it, without needing the real runtime.
const fakeChildScript = "#!/bin/sh\ntrap 'exit 0' TERM\necho ready\nwhile :; do sleep 1; done\n"

func fakeChildBinary(t *testing.T) string {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "fake-llama-server")
	if err := os.WriteFile(binary, []byte(fakeChildScript), 0755); err != nil {
		t.Fatal(err)
	}
	return binary
}

func writeShelfModel(t *testing.T, a *App, name string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(a.models, name), []byte("GGUFdata"), 0640); err != nil {
		t.Fatal(err)
	}
}

func appOn(t *testing.T, dir, binary string) *App {
	t.Helper()
	a, err := New(filepath.Join(dir, "models"), binary, filepath.Join(dir, "data"), 2)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	return a
}

func launchBody(t *testing.T, fields map[string]any) string {
	t.Helper()
	body, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func getState(t *testing.T, a *App) api.State {
	t.Helper()
	rec := request(t, a, "GET", "/api/state", "")
	if rec.Code != 200 {
		t.Fatal(rec.Body.String())
	}
	var state api.State
	if err := json.Unmarshal(rec.Body.Bytes(), &state); err != nil {
		t.Fatal(err)
	}
	return state
}

func findProfile(t *testing.T, state api.State, name string) (api.ServerProfile, bool) {
	t.Helper()
	for _, p := range state.ServerProfiles {
		if p.Name == name {
			return p, true
		}
	}
	return api.ServerProfile{}, false
}

func TestLaunchWithAutostartSavesProfile(t *testing.T) {
	a := testApp(t, fakeChildBinary(t))
	writeShelfModel(t, a, "smol.gguf")
	rec := request(t, a, "POST", "/api/runs", launchBody(t, map[string]any{
		"name": "smol", "model": "smol.gguf", "port": 18301,
		"context": 8192, "gpu_layers": 0, "args": []string{"--jinja"}, "env": map[string]string{},
		"autostart": true,
	}))
	if rec.Code != 201 {
		t.Fatalf("launch: %d %s", rec.Code, rec.Body.String())
	}
	var run api.Run
	if err := json.Unmarshal(rec.Body.Bytes(), &run); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { request(t, a, "POST", "/api/runs/"+run.ID+"/stop", "{}") })
	if run.Startup == nil || !run.Startup.Saved || run.Startup.ProfileID == "" {
		t.Fatalf("startup result = %+v", run.Startup)
	}
	if run.Launch.Autostart != nil || run.Launch.ProfileID != nil {
		t.Fatalf("request-only intent leaked into the recorded run: %+v", run.Launch)
	}
	profile, ok := findProfile(t, getState(t, a), "smol")
	if !ok || !profile.Autostart || profile.ID != run.Startup.ProfileID || profile.Launch.Port != 18301 || profile.Launch.Name != "smol" {
		t.Fatalf("saved profile = %+v (found %v)", profile, ok)
	}
	if !strings.Contains(strings.Join(profile.Launch.Args, " "), "--jinja") {
		t.Fatalf("profile lost args: %+v", profile.Launch)
	}
}

func TestExistingClientsLeaveServerProfilesUntouched(t *testing.T) {
	a := testApp(t, fakeChildBinary(t))
	writeShelfModel(t, a, "plain.gguf")
	// A client that knows nothing about the startup fields (no autostart,
	// no profile_id keys at all) must launch exactly as before and create
	// nothing in server_profiles.
	rec := request(t, a, "POST", "/api/runs", launchBody(t, map[string]any{
		"name": "plain", "model": "plain.gguf", "port": 18302,
		"context": 8192, "gpu_layers": 0, "args": []string{}, "env": map[string]string{},
	}))
	if rec.Code != 201 {
		t.Fatalf("launch: %d %s", rec.Code, rec.Body.String())
	}
	var run api.Run
	if err := json.Unmarshal(rec.Body.Bytes(), &run); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { request(t, a, "POST", "/api/runs/"+run.ID+"/stop", "{}") })
	if run.Startup != nil {
		t.Fatalf("startup result on a launch without intent: %+v", run.Startup)
	}
	state := getState(t, a)
	if len(state.ServerProfiles) != 0 {
		t.Fatalf("server profiles created without opt-in: %+v", state.ServerProfiles)
	}
	// The pre-existing per-file last-used profile still updates.
	if p := state.Profiles["plain.gguf"]; p.Port != 18302 {
		t.Fatalf("last-used launch settings not kept: %+v", p)
	}
}

func TestAdHocLaunchDoesNotInheritOrOverwriteStartupPreference(t *testing.T) {
	a := testApp(t, fakeChildBinary(t))
	writeShelfModel(t, a, "same.gguf")
	opted := launchAndStop(t, a, map[string]any{
		"name": "same", "model": "same.gguf", "port": 18303,
		"context": 8192, "gpu_layers": 0, "args": []string{}, "env": map[string]string{},
		"autostart": true,
	})
	if opted.Startup == nil || !opted.Startup.Saved {
		t.Fatalf("opt-in launch result = %+v", opted.Startup)
	}
	first, _ := findProfile(t, getState(t, a), "same")
	// An ad hoc relaunch under the same alias and model (no startup fields)
	// must not overwrite the saved startup settings.
	adhoc := launchAndStop(t, a, map[string]any{
		"name": "same", "model": "same.gguf", "port": 18304,
		"context": 2048, "gpu_layers": 0, "args": []string{"--temp", "0.2"}, "env": map[string]string{},
	})
	if adhoc.Startup != nil {
		t.Fatalf("ad hoc launch reported a startup result: %+v", adhoc.Startup)
	}
	again, _ := findProfile(t, getState(t, a), "same")
	if again.Launch.Port != first.Launch.Port || again.Launch.Context != first.Launch.Context || len(again.Launch.Args) != 0 {
		t.Fatalf("ad hoc launch overwrote saved startup settings: %+v", again)
	}
	// And it must not opt a new alias in either.
	if _, ok := findProfile(t, getState(t, a), "other"); ok {
		t.Fatal("unexpected profile for an alias that was never opted in")
	}
}

// launchAndStop launches through the API, waits for the child, and stops it
// so a follow-up launch can reuse the alias.
func launchAndStop(t *testing.T, a *App, fields map[string]any) api.Run {
	t.Helper()
	rec := request(t, a, "POST", "/api/runs", launchBody(t, fields))
	if rec.Code != 201 {
		t.Fatalf("launch: %d %s", rec.Code, rec.Body.String())
	}
	var run api.Run
	if err := json.Unmarshal(rec.Body.Bytes(), &run); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { request(t, a, "POST", "/api/runs/"+run.ID+"/stop", "{}") })
	request(t, a, "POST", "/api/runs/"+run.ID+"/stop", "{}")
	waitRunStopped(t, a, run.ID)
	return run
}

func TestExplicitOptOutNeedsTarget(t *testing.T) {
	a := testApp(t, fakeChildBinary(t))
	writeShelfModel(t, a, "off.gguf")
	// Opt in once.
	launchAndStop(t, a, map[string]any{
		"name": "off", "model": "off.gguf", "port": 18305,
		"context": 8192, "gpu_layers": 0, "args": []string{}, "env": map[string]string{},
		"autostart": true,
	})
	profile, _ := findProfile(t, getState(t, a), "off")
	// autostart:false without an explicit target is a no-op, not a surprise
	// clear of the same-named profile.
	launchAndStop(t, a, map[string]any{
		"name": "off", "model": "off.gguf", "port": 18306,
		"context": 8192, "gpu_layers": 0, "args": []string{}, "env": map[string]string{},
		"autostart": false,
	})
	if still, _ := findProfile(t, getState(t, a), "off"); !still.Autostart {
		t.Fatal("untargeted opt-out cleared the saved preference")
	}
	// Targeted opt-off: clears the preference, keeps the saved launch.
	rec := request(t, a, "POST", "/api/runs", launchBody(t, map[string]any{
		"name": "off", "model": "off.gguf", "port": 18307,
		"context": 8192, "gpu_layers": 0, "args": []string{}, "env": map[string]string{},
		"autostart": false, "profile_id": profile.ID,
	}))
	if rec.Code != 201 {
		t.Fatal(rec.Body.String())
	}
	var run api.Run
	if err := json.Unmarshal(rec.Body.Bytes(), &run); err != nil {
		t.Fatal(err)
	}
	if run.Startup == nil || !run.Startup.Saved || run.Startup.ProfileID != profile.ID {
		t.Fatalf("opt-off result = %+v", run.Startup)
	}
	after, ok := findProfile(t, getState(t, a), "off")
	if !ok {
		t.Fatal("opt-off deleted the saved profile")
	}
	if after.Autostart || after.Launch.Port != 18305 {
		t.Fatalf("opt-off changed more than the preference: %+v", after)
	}
}

func TestUnknownProfileIDRejectedBeforeSpawn(t *testing.T) {
	a := testApp(t, fakeChildBinary(t))
	writeShelfModel(t, a, "ghost.gguf")
	before := len(getState(t, a).Runs)
	rec := request(t, a, "POST", "/api/runs", launchBody(t, map[string]any{
		"name": "ghost", "model": "ghost.gguf", "port": 18307,
		"context": 8192, "gpu_layers": 0, "args": []string{}, "env": map[string]string{},
		"autostart": true, "profile_id": "nonexistent",
	}))
	if rec.Code != 400 {
		t.Fatalf("unknown profile launch = %d %s", rec.Code, rec.Body.String())
	}
	if len(getState(t, a).Runs) != before {
		t.Fatal("a rejected launch must not spawn a process")
	}
}

func TestServerProfileAutostartEndpoint(t *testing.T) {
	a := testApp(t, fakeChildBinary(t))
	writeShelfModel(t, a, "toggle.gguf")
	if rec := request(t, a, "POST", "/api/runs", launchBody(t, map[string]any{
		"name": "toggle", "model": "toggle.gguf", "port": 18308,
		"context": 8192, "gpu_layers": 0, "args": []string{}, "env": map[string]string{},
		"autostart": true,
	})); rec.Code != 201 {
		t.Fatal(rec.Body.String())
	}
	profile, _ := findProfile(t, getState(t, a), "toggle")

	// Turning autostart off must not stop or relaunch the running child.
	var runningRunID string
	for _, run := range getState(t, a).Runs {
		if run.Status == api.RunStatusRunning {
			runningRunID = run.ID
		}
	}
	if runningRunID == "" {
		t.Fatal("no running child to check")
	}
	rec := request(t, a, "POST", "/api/server-profiles/"+profile.ID+"/autostart", `{"enabled":false}`)
	if rec.Code != 200 {
		t.Fatalf("toggle off: %d %s", rec.Code, rec.Body.String())
	}
	var updated api.ServerProfile
	if err := json.Unmarshal(rec.Body.Bytes(), &updated); err != nil {
		t.Fatal(err)
	}
	if updated.Autostart || updated.ID != profile.ID {
		t.Fatalf("toggle response = %+v", updated)
	}
	for _, run := range getState(t, a).Runs {
		if run.ID == runningRunID {
			if run.Status != api.RunStatusRunning {
				t.Fatalf("stopping the preference stopped the run: %s", run.Status)
			}
			break
		}
	}

	// The preference can be turned back on without a relaunch, and it keeps
	// working when the model file is gone: profiles stay manageable.
	if rec := request(t, a, "POST", "/api/server-profiles/"+profile.ID+"/autostart", `{"enabled":true}`); rec.Code != 200 {
		t.Fatalf("toggle on: %d %s", rec.Code, rec.Body.String())
	}
	if p, _ := findProfile(t, getState(t, a), "toggle"); !p.Autostart {
		t.Fatal("toggle on did not persist")
	}

	// Unknown profile and malformed bodies are contract-shaped failures.
	if rec := request(t, a, "POST", "/api/server-profiles/missing/autostart", `{"enabled":true}`); rec.Code != 404 {
		t.Fatalf("unknown profile = %d", rec.Code)
	}
	if rec := request(t, a, "POST", "/api/server-profiles/"+profile.ID+"/autostart", `{}`); rec.Code != 400 {
		t.Fatalf("missing enabled = %d %s", rec.Code, rec.Body.String())
	}
}

func TestStartupPreferenceSurvivesModelDeletionUntilRelaunchAttempt(t *testing.T) {
	// A profile whose model is deleted keeps its preference; only an actual
	// startup attempt fails (reported later in the replay tests).
	dir := t.TempDir()
	a := appOn(t, dir, fakeChildBinary(t))
	writeShelfModel(t, a, "gone.gguf")
	if rec := request(t, a, "POST", "/api/runs", launchBody(t, map[string]any{
		"name": "gone", "model": "gone.gguf", "port": 18309,
		"context": 8192, "gpu_layers": 0, "args": []string{}, "env": map[string]string{},
		"autostart": true,
	})); rec.Code != 201 {
		t.Fatal(rec.Body.String())
	}
	if err := os.Remove(filepath.Join(a.models, "gone.gguf")); err != nil {
		t.Fatal(err)
	}
	if p, ok := findProfile(t, getState(t, a), "gone"); !ok || !p.Autostart {
		t.Fatalf("preference lost with the model file: %+v %v", p, ok)
	}
	// A restart replays it; the missing model is a per-profile failure that
	// keeps the preference and never blocks the panel.
	a.Close()
	b := appOn(t, dir, fakeChildBinary(t))
	b.AutostartSaved()
	if p, ok := findProfile(t, getState(t, b), "gone"); !ok || !p.Autostart {
		t.Fatalf("failed startup must keep the startup preference: %+v %v", p, ok)
	}
	if rec := request(t, b, "GET", "/api/state", ""); rec.Code != 200 {
		t.Fatal("panel must stay reachable after a failed autostart")
	}
}

func TestProfileSaveFailureKeepsRunAndPriorProfile(t *testing.T) {
	a := testApp(t, fakeChildBinary(t))
	writeShelfModel(t, a, "keep.gguf")
	// Establish a saved profile with a working database.
	launchAndStop(t, a, map[string]any{
		"name": "keep", "model": "keep.gguf", "port": 18310,
		"context": 8192, "gpu_layers": 0, "args": []string{}, "env": map[string]string{},
		"autostart": true,
	})
	before, _ := findProfile(t, getState(t, a), "keep")
	// Break persistence: the launch must still succeed (run supervised),
	// the startup result must report the failure, and the saved profile
	// must be exactly what it was before.
	if err := a.db.Close(); err != nil {
		t.Fatal(err)
	}
	rec := request(t, a, "POST", "/api/runs", launchBody(t, map[string]any{
		"name": "keep", "model": "keep.gguf", "port": 18311,
		"context": 4096, "gpu_layers": 0, "args": []string{}, "env": map[string]string{},
		"autostart": false, "profile_id": before.ID,
	}))
	if rec.Code != 201 {
		t.Fatalf("launch with broken persistence = %d %s", rec.Code, rec.Body.String())
	}
	var run api.Run
	if err := json.Unmarshal(rec.Body.Bytes(), &run); err != nil {
		t.Fatal(err)
	}
	if run.Startup == nil || run.Startup.Saved {
		t.Fatalf("broken persistence must report unsaved: %+v", run.Startup)
	}
	if run.Status != api.RunStatusRunning {
		t.Fatalf("run must stay supervised despite the save failure: %+v", run.Status)
	}
	after, ok := findProfile(t, getState(t, a), "keep")
	if !ok || !after.Autostart || after.Launch.Port != before.Launch.Port {
		t.Fatalf("prior saved profile was not retained: %+v (found %v)", after, ok)
	}
}

// TestAutostartSaveFailureAnnotesRunError pins the case where the run itself
// persists fine and only the preference write fails: the unsaved preference
// becomes the run's error note, visible without inspecting the startup
// result.
func TestAutostartSaveFailureAnnotesRunError(t *testing.T) {
	a := testApp(t, fakeChildBinary(t))
	writeShelfModel(t, a, "note.gguf")
	opted := launchAndStop(t, a, map[string]any{
		"name": "note", "model": "note.gguf", "port": 18321,
		"context": 8192, "gpu_layers": 0, "args": []string{}, "env": map[string]string{},
		"autostart": true,
	})
	if opted.Startup == nil || !opted.Startup.Saved {
		t.Fatalf("opt-in launch result = %+v", opted.Startup)
	}
	// Remove only the server_profiles table: the run history still persists,
	// so the launch reports no other error and the annotation is the only
	// carrier of the save failure.
	if _, err := a.db.Exec(`DROP TABLE server_profiles`); err != nil {
		t.Fatal(err)
	}
	rec := request(t, a, "POST", "/api/runs", launchBody(t, map[string]any{
		"name": "note", "model": "note.gguf", "port": 18322,
		"context": 8192, "gpu_layers": 0, "args": []string{}, "env": map[string]string{},
		"autostart": true, "profile_id": opted.Startup.ProfileID,
	}))
	if rec.Code != 201 {
		t.Fatalf("launch with only the profile table missing = %d %s", rec.Code, rec.Body.String())
	}
	var run api.Run
	if err := json.Unmarshal(rec.Body.Bytes(), &run); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { request(t, a, "POST", "/api/runs/"+run.ID+"/stop", "{}") })
	if run.Startup == nil || run.Startup.Saved {
		t.Fatalf("preference write must report unsaved: %+v", run.Startup)
	}
	if !strings.HasPrefix(run.Error, "Autostart preference was not saved: ") {
		t.Fatalf("run error note = %q", run.Error)
	}
}

// --- startup replay ---

func waitRunStopped(t *testing.T, a *App, id string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		for _, run := range getState(t, a).Runs {
			if run.ID == id && (run.Status == api.RunStatusStopped || run.Status == api.RunStatusFailed) {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("run %s never settled", id)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestAutostartReplayAfterManagerRestart(t *testing.T) {
	dir := t.TempDir()
	a := appOn(t, dir, fakeChildBinary(t))
	writeShelfModel(t, a, "replay.gguf")
	rec := request(t, a, "POST", "/api/runs", launchBody(t, map[string]any{
		"name": "replay", "model": "replay.gguf", "port": 18312,
		"context": 8192, "gpu_layers": 0, "args": []string{"--jinja"}, "env": map[string]string{},
		"autostart": true,
	}))
	if rec.Code != 201 {
		t.Fatal(rec.Body.String())
	}
	var first api.Run
	if err := json.Unmarshal(rec.Body.Bytes(), &first); err != nil {
		t.Fatal(err)
	}
	// A second model without opt-in must NOT come back.
	rec = request(t, a, "POST", "/api/runs", launchBody(t, map[string]any{
		"name": "ephemeral", "model": "replay.gguf", "port": 18313,
		"context": 8192, "gpu_layers": 0, "args": []string{}, "env": map[string]string{},
	}))
	if rec.Code != 201 {
		t.Fatal(rec.Body.String())
	}
	a.Close()

	b := appOn(t, dir, fakeChildBinary(t))
	if running := runningRuns(getState(t, b)); len(running) != 0 {
		t.Fatalf("replay must not run before it is invoked: %+v", running)
	}
	b.AutostartSaved()
	runs := runningRuns(getState(t, b))
	if len(runs) != 1 {
		t.Fatalf("replay launched %d runs, want exactly the opted-in one", len(runs))
	}
	restarted := runs[0]
	if restarted.Launch.Name != "replay" || restarted.Launch.Port != 18312 {
		t.Fatalf("replayed with a different identity: %+v", restarted.Launch)
	}
	if restarted.ID == first.ID {
		t.Fatal("replay adopted a historical run")
	}
	// History from the previous manager stays demoted, never adopted.
	for _, run := range getState(t, b).Runs {
		if run.ID == first.ID && run.Status == api.RunStatusRunning {
			t.Fatal("stale history row claims to be live")
		}
	}
	// One manager start = one attempt; replaying twice adds no duplicates.
	b.AutostartSaved()
	if runs := runningRuns(getState(t, b)); len(runs) != 1 {
		t.Fatalf("second replay duplicated the run: %+v", runs)
	}
}

func runningRuns(state api.State) []api.Run {
	var out []api.Run
	for _, run := range state.Runs {
		if run.Status == api.RunStatusRunning || run.Status == api.RunStatusStopping {
			out = append(out, run)
		}
	}
	return out
}

func TestAutostartReplayAppliesHostDefaultsOnce(t *testing.T) {
	cfg := &config.Effective{
		Launch: config.LaunchPolicy{
			ContextSize: config.DefaultContextSize,
			GPULayers:   config.DefaultGPULayers,
			Args:        []string{"--jinja", "--top-k", "5"},
			Env:         map[string]string{"HOST_DEFAULT": "one"},
		},
	}
	dir := t.TempDir()
	mk := func() *App {
		a, err := NewWithConfig(filepath.Join(dir, "models"), fakeChildBinary(t), filepath.Join(dir, "data"), 2, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(a.Close)
		return a
	}
	a := mk()
	writeShelfModel(t, a, "defaults.gguf")
	rec := request(t, a, "POST", "/api/runs", launchBody(t, map[string]any{
		"name": "defaults", "model": "defaults.gguf", "port": 18314,
		"context": 8192, "gpu_layers": 0, "args": []string{"--temp", "0.4"}, "env": map[string]string{},
		"autostart": true,
	}))
	if rec.Code != 201 {
		t.Fatal(rec.Body.String())
	}
	a.Close()

	b := mk()
	b.AutostartSaved()
	runs := runningRuns(getState(t, b))
	if len(runs) != 1 {
		t.Fatalf("want one replayed run, got %+v", runs)
	}
	command := strings.Join(runs[0].Command, " ")
	for _, flag := range []string{"--jinja", "--top-k"} {
		if n := strings.Count(command, flag); n != 1 {
			t.Fatalf("%s appears %d times in the replayed command (defaults applied twice): %s", flag, n, command)
		}
	}
	if n := strings.Count(command, "--temp"); n != 1 {
		t.Fatalf("explicit args duplicated on replay: %s", command)
	}
}

func TestAutostartOneFailureDoesNotBlockOthers(t *testing.T) {
	dir := t.TempDir()
	a := appOn(t, dir, fakeChildBinary(t))
	writeShelfModel(t, a, "good.gguf")
	if rec := request(t, a, "POST", "/api/runs", launchBody(t, map[string]any{
		"name": "good", "model": "good.gguf", "port": 18316,
		"context": 8192, "gpu_layers": 0, "args": []string{}, "env": map[string]string{},
		"autostart": true,
	})); rec.Code != 201 {
		t.Fatal(rec.Body.String())
	}
	// The broken entry stages a profile for a model file that does not
	// exist: through the launch API that would be refused before spawning,
	// so the profile is saved directly — exactly what a later-deleted file
	// leaves behind.
	if err := saveProfileDirect(a, "broken", "missing.gguf", 18315); err != nil {
		t.Fatal(err)
	}
	a.Close()

	b := appOn(t, dir, fakeChildBinary(t))
	b.AutostartSaved()
	runs := runningRuns(getState(t, b))
	if len(runs) != 1 || runs[0].Launch.Name != "good" {
		t.Fatalf("failed profile blocked the healthy one: %+v", runs)
	}
	if p, ok := findProfile(t, getState(t, b), "broken"); !ok || !p.Autostart {
		t.Fatalf("failed profile lost its preference: %+v %v", p, ok)
	}
}

func TestAutostartConfiguredYAMLRunsBeforeSavedProfiles(t *testing.T) {
	// Coexistence: when this plan ships before the system-only YAML cutover,
	// enabled YAML profiles still run first; a saved profile colliding with
	// a YAML alias or port is reported and keeps its preference.
	cfg := &config.Effective{
		Launch: config.LaunchPolicy{ContextSize: config.DefaultContextSize, GPULayers: config.DefaultGPULayers, Args: []string{}, Env: map[string]string{}},
		Profiles: map[string]config.EffectiveProfile{
			"yaml-first": {Name: "collide", Model: "shared.gguf", Port: 18317, Autostart: true, Context: 8192, GPULayers: 0, Args: []string{}, Env: map[string]string{}},
		},
	}
	dir := t.TempDir()
	mk := func() *App {
		a, err := NewWithConfig(filepath.Join(dir, "models"), fakeChildBinary(t), filepath.Join(dir, "data"), 2, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(a.Close)
		return a
	}
	a := mk()
	writeShelfModel(t, a, "shared.gguf")
	// Save a UI profile that would collide (same name and port). The launch
	// itself is refused for the alias clash, so stage the profile directly.
	if err := saveProfileDirect(a, "collide", "shared.gguf", 18317); err != nil {
		t.Fatal(err)
	}
	a.Close()

	b := mk()
	b.AutostartConfigured()
	b.AutostartSaved()
	runs := runningRuns(getState(t, b))
	if len(runs) != 1 {
		t.Fatalf("expected exactly the YAML profile to run: %+v", runs)
	}
	if runs[0].Launch.Name != "collide" {
		t.Fatalf("unexpected winner: %+v", runs[0].Launch)
	}
	if p, ok := findProfile(t, getState(t, b), "collide"); !ok || !p.Autostart {
		t.Fatalf("colliding saved profile must retain its preference: %+v %v", p, ok)
	}
	// The panel and history remain fully functional.
	if rec := request(t, b, "GET", "/api/state", ""); rec.Code != 200 {
		t.Fatal("panel must stay reachable")
	}
}

func saveProfileDirect(a *App, name, model string, port int) error {
	intent := &launchIntent{autostart: true, hasFlag: true}
	result := a.applyLaunchIntent(intent, api.Launch{
		Name: name, Model: model, Port: port, Context: 8192,
		Args: []string{}, Env: map[string]string{},
	})
	if !result.Saved {
		return fmt.Errorf("save failed: %s", result.Error)
	}
	return nil
}
