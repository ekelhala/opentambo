package desk

// Error and fallback paths around saved server profiles: documents that
// fall back to row columns, startup intents that never spawn, and preference
// saves that must report storage trouble honestly instead of drifting.

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ekelhala/opentambo/internal/desk/api"
	"github.com/ekelhala/opentambo/internal/desk/store"
)

func TestLoadedProfileRowsFallBackToColumnsAndKeepOrder(t *testing.T) {
	dir := t.TempDir()
	a := appOn(t, dir, fakeChildBinary(t))
	// Both rows share one creation timestamp: the id breaks the tie, and the
	// empty documents fall back to the row's own model and name columns.
	now := time.Now().UTC().Truncate(time.Millisecond)
	for _, seed := range []struct{ id, name string }{{"bbb", "second"}, {"aaa", "first"}} {
		if err := store.SaveServerProfile(a.db, store.ServerProfile{
			ID: seed.id, APIName: seed.name, Model: "seed.gguf",
			SpecJSON: `{"context":512,"gpu_layers":0,"port":18340,"args":[],"env":{}}`,
			Created:  now, Updated: now,
		}); err != nil {
			t.Fatal(err)
		}
	}
	a.Close()

	b := appOn(t, dir, fakeChildBinary(t))
	profiles := getState(t, b).ServerProfiles
	if len(profiles) != 2 || profiles[0].Name != "first" || profiles[1].Name != "second" {
		t.Fatalf("stable creation order = %+v", profiles)
	}
	if profiles[0].Launch.Model != "seed.gguf" || profiles[0].Launch.Name != "first" {
		t.Fatalf("column fallbacks = %+v", profiles[0].Launch)
	}
}

func TestStartupIntentFieldRejectionsNeverSpawn(t *testing.T) {
	a := testApp(t, fakeChildBinary(t))
	id := launchProfileID(t, a, "solo", "solo.gguf", 18341)
	cases := []struct {
		name, body, want string
	}{
		{"empty profile id", `{"model":"solo.gguf","port":18342,"profile_id":""}`, "profile_id must not be empty"},
		{"target without preference", `{"model":"solo.gguf","port":18342,"profile_id":"` + id + `"}`, "autostart preference is required"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := request(t, a, "POST", "/api/runs", c.body)
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), c.want) {
				t.Fatalf("launch with broken startup fields = %d %s", rec.Code, rec.Body.String())
			}
		})
	}
	for _, run := range getState(t, a).Runs {
		if run.Status == api.RunStatusRunning || run.Status == api.RunStatusStopping {
			t.Fatal("a rejected startup intent must never spawn a child")
		}
	}
}

func TestAutostartLaunchDerivesProfileNameFromModel(t *testing.T) {
	a := testApp(t, fakeChildBinary(t))
	writeShelfModel(t, a, "stem.gguf")
	rec := request(t, a, "POST", "/api/runs", launchBody(t, map[string]any{
		"model": "stem.gguf", "port": 18343, "context": 2048, "autostart": true,
	}))
	if rec.Code != 201 {
		t.Fatalf("launch = %d %s", rec.Code, rec.Body.String())
	}
	defer stopRun(t, a, decodeRunID(t, rec.Body.String()))
	profile, ok := findProfile(t, getState(t, a), "stem")
	if !ok || !profile.Autostart {
		t.Fatalf("opt-in launch did not save under the default model name: %+v %v", profile, ok)
	}
}

func TestTargetedLaunchCannotStealAnotherProfileName(t *testing.T) {
	a := testApp(t, fakeChildBinary(t))
	writeShelfModel(t, a, "two.gguf")
	p1 := launchProfileID(t, a, "p1", "two.gguf", 18344)
	launchProfileID(t, a, "p2", "two.gguf", 18345)
	rec := request(t, a, "POST", "/api/runs", launchBody(t, map[string]any{
		"name": "p2", "model": "two.gguf", "port": 18346, "context": 2048,
		"autostart": true, "profile_id": p1,
	}))
	if rec.Code != 201 {
		t.Fatalf("launch = %d %s", rec.Code, rec.Body.String())
	}
	defer stopRun(t, a, decodeRunID(t, rec.Body.String()))
	var run api.Run
	if err := json.Unmarshal(rec.Body.Bytes(), &run); err != nil {
		t.Fatal(err)
	}
	// The child still launches, but the stolen name is refused as a save:
	// the claiming profile keeps its own untouched document.
	if run.Startup == nil || run.Startup.Saved ||
		!strings.Contains(run.Startup.Error, "already uses the model name p2") {
		t.Fatalf("startup result = %+v", run.Startup)
	}
	if p, _ := findProfile(t, getState(t, a), "p2"); p.Launch.Port != 18345 {
		t.Fatalf("the refused save replaced the claiming profile's document: %+v", p)
	}
}

func TestHiddenStoreRowBlocksAutostartSave(t *testing.T) {
	a := testApp(t, fakeChildBinary(t))
	writeShelfModel(t, a, "ghost.gguf")
	// A row planted straight into the database is invisible to the working
	// set: the UNIQUE constraint is the last line of defense and must
	// surface through the startup result.
	if err := store.SaveServerProfile(a.db, store.ServerProfile{
		ID: "ghost1", APIName: "ghost", Model: "else.gguf",
		SpecJSON: `{"name":"ghost","model":"else.gguf","context":512,"gpu_layers":0,"port":18348,"args":[],"env":{}}`,
		Created:  time.Now().UTC(), Updated: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	rec := request(t, a, "POST", "/api/runs", launchBody(t, map[string]any{
		"name": "ghost", "model": "ghost.gguf", "port": 18347, "context": 2048, "autostart": true,
	}))
	if rec.Code != 201 {
		t.Fatalf("launch = %d %s", rec.Code, rec.Body.String())
	}
	defer stopRun(t, a, decodeRunID(t, rec.Body.String()))
	var run api.Run
	if err := json.Unmarshal(rec.Body.Bytes(), &run); err != nil {
		t.Fatal(err)
	}
	if run.Startup == nil || run.Startup.Saved ||
		!strings.Contains(run.Startup.Error, "already uses that API model name") {
		t.Fatalf("startup result over a hidden row = %+v", run.Startup)
	}
}

func TestAutostartSavesOverVanishedRowsReportFailure(t *testing.T) {
	a := testApp(t, fakeChildBinary(t))
	writeShelfModel(t, a, "vanished.gguf")
	id := launchProfileID(t, a, "gone", "vanished.gguf", 18349)
	// plan-1 has no profile-delete API yet: remove the row underneath the
	// working set directly to simulate the vanished target.
	if _, err := a.db.Exec(`DELETE FROM server_profiles WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}

	// The Servers-style toggle reports the save failure explicitly.
	rec := request(t, a, "POST", "/api/server-profiles/"+id+"/autostart", `{"enabled": false}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "could not save the autostart preference") {
		t.Fatalf("toggle over a vanished row: %d %s", rec.Code, rec.Body.String())
	}

	// A launch turning the preference off over the vanished row reports the
	// generic save failure instead of pretending success.
	launchRec := request(t, a, "POST", "/api/runs", launchBody(t, map[string]any{
		"name": "gone", "model": "vanished.gguf", "port": 18350, "context": 2048,
		"autostart": false, "profile_id": id,
	}))
	if launchRec.Code != 201 {
		t.Fatalf("targeted launch: %d %s", launchRec.Code, launchRec.Body.String())
	}
	defer stopRun(t, a, decodeRunID(t, launchRec.Body.String()))
	var run api.Run
	if err := json.Unmarshal(launchRec.Body.Bytes(), &run); err != nil {
		t.Fatal(err)
	}
	if run.Startup == nil || run.Startup.Saved ||
		run.Startup.Error != "autostart preference could not be saved" {
		t.Fatalf("startup result over a vanished row = %+v", run.Startup)
	}
}

func TestAutostartToggleRejectsMalformedBody(t *testing.T) {
	a := testApp(t, fakeChildBinary(t))
	id := launchProfileID(t, a, "solo", "solo.gguf", 18351)
	rec := request(t, a, "POST", "/api/server-profiles/"+id+"/autostart", `{oops`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("malformed toggle body = %d %s", rec.Code, rec.Body.String())
	}
}

func TestApplyLaunchIntentStaleTargetReports(t *testing.T) {
	// The direct seam covers the race window where the profile is deleted
	// between validating the request intent and persisting it.
	a := testApp(t, fakeChildBinary(t))
	result := a.applyLaunchIntent(&launchIntent{profileID: "gone", autostart: true, hasFlag: true},
		api.Launch{Model: "x.gguf", Name: "stale"})
	if result == nil || result.Saved ||
		!strings.Contains(result.Error, "targeted server profile no longer exists") {
		t.Fatalf("stale target result = %+v", result)
	}
	if len(getState(t, a).ServerProfiles) != 0 {
		t.Fatal("a vanished target must not create a profile")
	}
}

// --- helpers (plan-1 surface: profiles are created by launch intents) ---

// launchProfileID launches with the autostart intent and returns the saved
// profile's id, stopping the child when the test ends.
func launchProfileID(t *testing.T, a *App, name, model string, port int) string {
	t.Helper()
	writeShelfModel(t, a, model)
	rec := request(t, a, "POST", "/api/runs", launchBody(t, map[string]any{
		"name": name, "model": model, "port": port, "context": 2048, "autostart": true,
	}))
	if rec.Code != 201 {
		t.Fatalf("opt-in launch %s = %d %s", name, rec.Code, rec.Body.String())
	}
	profile, ok := findProfile(t, getState(t, a), name)
	if !ok {
		t.Fatalf("opt-in launch saved no profile for %s", name)
	}
	// Stop the child and wait until the run settles: a run still marked
	// "stopping" keeps claiming the model name against later launches.
	id := decodeRunID(t, rec.Body.String())
	request(t, a, "POST", "/api/runs/"+id+"/stop", "{}")
	waitRunStopped(t, a, id)
	return profile.ID
}

func decodeRunID(t *testing.T, body string) string {
	t.Helper()
	var run api.Run
	if err := json.Unmarshal([]byte(body), &run); err != nil {
		t.Fatal(err)
	}
	return run.ID
}

func stopRun(t *testing.T, a *App, id string) {
	t.Helper()
	request(t, a, "POST", "/api/runs/"+id+"/stop", "{}")
}
