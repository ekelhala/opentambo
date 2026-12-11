package desk

// Web-managed server profiles (cutover plan): full CRUD without spawning,
// on-demand launch through the validated pipeline, and the migrated
// defaults_mode=absolute contract. Deleting or editing a profile never
// touches a running process.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ekelhala/opentambo/internal/config"
	"github.com/ekelhala/opentambo/internal/desk/api"
	"github.com/ekelhala/opentambo/internal/desk/store"
)

func profileBody(t *testing.T, autostart bool, fields map[string]any) string {
	t.Helper()
	return fmt.Sprintf(`{"autostart": %t, "launch": %s}`, autostart, launchBody(t, fields))
}

func saveProfileViaAPI(t *testing.T, a *App, autostart bool, fields map[string]any) api.ServerProfile {
	t.Helper()
	rec := request(t, a, "POST", "/api/server-profiles", profileBody(t, autostart, fields))
	if rec.Code != 201 {
		t.Fatalf("create profile: %d %s", rec.Code, rec.Body.String())
	}
	var profile api.ServerProfile
	if err := json.Unmarshal(rec.Body.Bytes(), &profile); err != nil {
		t.Fatal(err)
	}
	return profile
}

func launchProfileViaAPI(t *testing.T, a *App, id string) (api.Run, int, string) {
	t.Helper()
	rec := request(t, a, "POST", "/api/server-profiles/"+id+"/launch", "")
	var run api.Run
	if rec.Code == 201 {
		if err := json.Unmarshal(rec.Body.Bytes(), &run); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { request(t, a, "POST", "/api/runs/"+run.ID+"/stop", "{}") })
	}
	return run, rec.Code, rec.Body.String()
}

func TestCreateServerProfileSavesWithoutLaunching(t *testing.T) {
	a := testApp(t, fakeChildBinary(t))
	writeShelfModel(t, a, "shelf.gguf")
	profile := saveProfileViaAPI(t, a, false, map[string]any{
		"name": "quiet", "model": "shelf.gguf", "port": 18401,
		"context": 8192, "gpu_layers": 0, "args": []string{"--parallel", "2"}, "env": map[string]string{"HOST_EX": "keep"},
	})
	if profile.ID == "" || profile.Name != "quiet" || profile.Autostart {
		t.Fatalf("created profile = %+v", profile)
	}
	state := getState(t, a)
	if len(state.Runs) != 0 {
		t.Fatalf("saving a profile must not launch anything: %+v", state.Runs)
	}
	if len(state.ServerProfiles) != 1 {
		t.Fatalf("state.server_profiles = %+v", state.ServerProfiles)
	}
	// The API name is unique among saved profiles.
	if rec := request(t, a, "POST", "/api/server-profiles", profileBody(t, true, map[string]any{
		"name": "quiet", "model": "shelf.gguf", "port": 18402,
		"context": 8192, "gpu_layers": 0, "args": []string{}, "env": map[string]string{},
	})); rec.Code != 409 {
		t.Fatalf("duplicate name = %d %s", rec.Code, rec.Body.String())
	}
	// An unnamed profile adopts the model stem, like a launch does.
	named := saveProfileViaAPI(t, a, false, map[string]any{
		"model": "shelf.gguf", "port": 18403,
		"context": 8192, "gpu_layers": 0, "args": []string{}, "env": map[string]string{},
	})
	if named.Name != "shelf" {
		t.Fatalf("default alias = %q", named.Name)
	}
}

func TestCreateServerProfileValidation(t *testing.T) {
	a := testApp(t, fakeChildBinary(t))
	// The model file does not have to exist yet: profiles stay savable for
	// downloads that have not finished.
	if rec := request(t, a, "POST", "/api/server-profiles", profileBody(t, false, map[string]any{
		"name": "future", "model": "arrives-later.gguf", "port": 18404,
		"context": 8192, "gpu_layers": 0, "args": []string{}, "env": map[string]string{},
	})); rec.Code != 201 {
		t.Fatalf("save without the file present = %d %s", rec.Code, rec.Body.String())
	}
	for name, body := range map[string]string{
		"port below range": profileBody(t, false, map[string]any{
			"name": "bad", "model": "m.gguf", "port": 80, "context": 512, "gpu_layers": 0, "args": []string{}, "env": map[string]string{},
		}),
		"negative context": profileBody(t, false, map[string]any{
			"name": "bad", "model": "m.gguf", "port": 18405, "context": -1, "gpu_layers": 0, "args": []string{}, "env": map[string]string{},
		}),
		"owned argument": profileBody(t, false, map[string]any{
			"name": "bad", "model": "m.gguf", "port": 18405, "context": 512, "gpu_layers": 0, "args": []string{"--model"}, "env": map[string]string{},
		}),
		"owned environment": profileBody(t, false, map[string]any{
			"name": "bad", "model": "m.gguf", "port": 18405, "context": 512, "gpu_layers": 0, "args": []string{}, "env": map[string]string{"LLAMA_ARG_HOST": "0.0.0.0"},
		}),
		"launch-request fields in the document": profileBody(t, false, map[string]any{
			"name": "bad", "model": "m.gguf", "port": 18405, "context": 512, "gpu_layers": 0, "args": []string{}, "env": map[string]string{}, "autostart": true,
		}),
		"missing model": `{"autostart": false, "launch": {"name":"bad","context":512,"gpu_layers":0,"port":18405,"args":[],"env":{}}}`,
	} {
		rec := request(t, a, "POST", "/api/server-profiles", body)
		if rec.Code != 400 {
			t.Fatalf("%s: expected 400, got %d %s", name, rec.Code, rec.Body.String())
		}
	}
}

func TestLaunchServerProfileEndpoint(t *testing.T) {
	a := testApp(t, fakeChildBinary(t))
	writeShelfModel(t, a, "ondemand.gguf")
	profile := saveProfileViaAPI(t, a, false, map[string]any{
		"name": "ondemand", "model": "ondemand.gguf", "port": 18406,
		"context": 4096, "gpu_layers": 0, "args": []string{}, "env": map[string]string{},
	})
	run, code, body := launchProfileViaAPI(t, a, profile.ID)
	if code != 201 {
		t.Fatalf("launch on demand = %d %s", code, body)
	}
	if run.Launch.Name != "ondemand" || run.Launch.Port != 18406 || run.Startup != nil {
		t.Fatalf("launched run = %+v", run)
	}
	// The stored profile is untouched by a launch: same id, same
	// preference, same document.
	after, ok := findProfile(t, getState(t, a), "ondemand")
	if !ok || after.ID != profile.ID || after.Autostart || after.Launch.Port != 18406 {
		t.Fatalf("profile changed by an on-demand launch: %+v", after)
	}
	// A second launch collides with the running alias and spawns nothing.
	_, code, body = launchProfileViaAPI(t, a, profile.ID)
	if code == 201 {
		t.Fatalf("colliding launch must fail: %s", body)
	}
	if _, code, _ := launchProfileViaAPI(t, a, "missing-id"); code != 404 {
		t.Fatalf("unknown profile = %d", code)
	}
}

func TestUpdateServerProfileTakesEffectOnNextLaunch(t *testing.T) {
	a := testApp(t, fakeChildBinary(t))
	writeShelfModel(t, a, "edit.gguf")
	profile := saveProfileViaAPI(t, a, false, map[string]any{
		"name": "edit", "model": "edit.gguf", "port": 18407,
		"context": 8192, "gpu_layers": 0, "args": []string{}, "env": map[string]string{},
	})
	run, code, body := launchProfileViaAPI(t, a, profile.ID)
	if code != 201 {
		t.Fatalf("launch = %d %s", code, body)
	}
	// Editing while the server runs: the edit is saved, the process is
	// untouched, and the preference flips.
	rec := request(t, a, "PUT", "/api/server-profiles/"+profile.ID, profileBody(t, true, map[string]any{
		"name": "edit", "model": "edit.gguf", "port": 18408,
		"context": 16384, "gpu_layers": 0, "args": []string{}, "env": map[string]string{},
	}))
	if rec.Code != 200 {
		t.Fatalf("update = %d %s", rec.Code, rec.Body.String())
	}
	running := runningRuns(getState(t, a))
	if len(running) != 1 || running[0].Launch.Port != 18407 {
		t.Fatalf("editing a profile must not touch the running server: %+v", running)
	}
	request(t, a, "POST", "/api/runs/"+run.ID+"/stop", "{}")
	waitRunStopped(t, a, run.ID)
	next, code, body := launchProfileViaAPI(t, a, profile.ID)
	if code != 201 {
		t.Fatalf("relaunch = %d %s", code, body)
	}
	if next.Launch.Port != 18408 || next.Launch.Context != 16384 {
		t.Fatalf("edits did not take effect on the next launch: %+v", next.Launch)
	}
	updated, _ := findProfile(t, getState(t, a), "edit")
	if !updated.Autostart || updated.ID != profile.ID {
		t.Fatalf("update lost identity or the new preference: %+v", updated)
	}
}

func TestUpdateServerProfileRejectsConflictsAndUnknown(t *testing.T) {
	a := testApp(t, fakeChildBinary(t))
	first := saveProfileViaAPI(t, a, false, map[string]any{
		"name": "first", "model": "one.gguf", "port": 18409,
		"context": 8192, "gpu_layers": 0, "args": []string{}, "env": map[string]string{},
	})
	second := saveProfileViaAPI(t, a, false, map[string]any{
		"name": "second", "model": "two.gguf", "port": 18410,
		"context": 8192, "gpu_layers": 0, "args": []string{}, "env": map[string]string{},
	})
	// Renaming onto a name another profile claims is refused.
	if rec := request(t, a, "PUT", "/api/server-profiles/"+second.ID, profileBody(t, false, map[string]any{
		"name": "first", "model": "two.gguf", "port": 18411,
		"context": 8192, "gpu_layers": 0, "args": []string{}, "env": map[string]string{},
	})); rec.Code != 409 {
		t.Fatalf("rename onto an existing name = %d %s", rec.Code, rec.Body.String())
	}
	// The refused update leaves the stored document intact.
	kept, _ := findProfile(t, getState(t, a), "second")
	if kept.Launch.Port != 18410 || kept.Name != "second" {
		t.Fatalf("refused update mutated the profile: %+v", kept)
	}
	if rec := request(t, a, "PUT", "/api/server-profiles/missing", profileBody(t, false, map[string]any{
		"name": "x", "model": "m.gguf", "port": 18412,
		"context": 8192, "gpu_layers": 0, "args": []string{}, "env": map[string]string{},
	})); rec.Code != 404 {
		t.Fatalf("update unknown id = %d", rec.Code)
	}
	if rec := request(t, a, "DELETE", "/api/server-profiles/"+first.ID, ""); rec.Code != 200 {
		t.Fatalf("delete = %d %s", rec.Code, rec.Body.String())
	}
}

func TestDeleteServerProfileKeepsRunningServer(t *testing.T) {
	a := testApp(t, fakeChildBinary(t))
	writeShelfModel(t, a, "gone.gguf")
	profile := saveProfileViaAPI(t, a, true, map[string]any{
		"name": "gone", "model": "gone.gguf", "port": 18413,
		"context": 8192, "gpu_layers": 0, "args": []string{}, "env": map[string]string{},
	})
	run, code, body := launchProfileViaAPI(t, a, profile.ID)
	if code != 201 {
		t.Fatalf("launch = %d %s", code, body)
	}
	rec := request(t, a, "DELETE", "/api/server-profiles/"+profile.ID, "")
	if rec.Code != 200 {
		t.Fatalf("delete = %d %s", rec.Code, rec.Body.String())
	}
	var removed api.RemoveResult
	if err := json.Unmarshal(rec.Body.Bytes(), &removed); err != nil {
		t.Fatal(err)
	}
	if !removed.Removed {
		t.Fatalf("remove result = %+v", removed)
	}
	running := runningRuns(getState(t, a))
	if len(running) != 1 || running[0].ID != run.ID {
		t.Fatalf("deleting a profile stopped its running server: %+v", running)
	}
	if len(getState(t, a).ServerProfiles) != 0 {
		t.Fatalf("deleted profile still projected")
	}
	if rec := request(t, a, "DELETE", "/api/server-profiles/"+profile.ID, ""); rec.Code != 404 {
		t.Fatalf("second delete = %d", rec.Code)
	}
	// The deletion is durable: a fresh app never sees the profile again.
	// (appOn expects the parent directory holding models/ and data/.)
	dir := filepath.Dir(a.data)
	a.Close()
	b := appOn(t, dir, fakeChildBinary(t))
	if len(getState(t, b).ServerProfiles) != 0 {
		t.Fatalf("deleted profile came back after restart")
	}
}

func TestMigratedProfileLaunchesExactlyAsLegacy(t *testing.T) {
	// defaults_mode=absolute marks imported legacy profiles: their document
	// is the complete resolved specification (args replaced the inherited
	// ones), so replay must not layer host launch_defaults.args underneath.
	cfg := &config.Effective{
		Launch: config.LaunchPolicy{
			ContextSize: config.DefaultContextSize, GPULayers: config.DefaultGPULayers,
			Args: []string{"--jinja"}, Env: map[string]string{},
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
	writeShelfModel(t, a, "legacy.gguf")
	writeShelfModel(t, a, "web.gguf")
	spec := api.Launch{
		Name: "legacy", Model: "legacy.gguf", Context: 4096, GPULayers: 3, Port: 18414,
		Args: []string{"--temp", "0.2"}, Env: map[string]string{"CUDA_VISIBLE_DEVICES": "0"},
	}
	encoded, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := store.SaveServerProfile(a.db, store.ServerProfile{
		ID: "migrated1", APIName: "legacy", Model: "legacy.gguf", SpecJSON: string(encoded),
		Autostart: true, Mode: store.ModeAbsolute, Created: now, Updated: now,
	}); err != nil {
		t.Fatal(err)
	}
	// A web-saved profile (inherit) keeps the host default argument.
	saveProfileViaAPI(t, a, true, map[string]any{
		"name": "web", "model": "web.gguf", "port": 18415,
		"context": 8192, "gpu_layers": 0, "args": []string{}, "env": map[string]string{},
	})
	a.Close()

	b := mk()
	b.AutostartSaved()
	byName := map[string]api.Run{}
	for _, run := range runningRuns(getState(t, b)) {
		byName[run.Launch.Name] = run
	}
	if len(byName) != 2 {
		t.Fatalf("both opted-in profiles must run: %+v", byName)
	}
	legacyCommand := strings.Join(byName["legacy"].Command, " ")
	if strings.Contains(legacyCommand, "--jinja") {
		t.Fatalf("an absolute (migrated) profile must not gain host default args: %s", legacyCommand)
	}
	if n := strings.Count(legacyCommand, "--temp"); n != 1 {
		t.Fatalf("legacy args must survive exactly once: %s", legacyCommand)
	}
	if byName["legacy"].Launch.Context != 4096 || byName["legacy"].Launch.GPULayers != 3 {
		t.Fatalf("resolved legacy scalars were not honored: %+v", byName["legacy"].Launch)
	}
	webCommand := strings.Join(byName["web"].Command, " ")
	if n := strings.Count(webCommand, "--jinja"); n != 1 {
		t.Fatalf("a web profile must gain the host default argument exactly once: %s", webCommand)
	}
}

func TestSavedProfilesSurviveReopenThroughCRUD(t *testing.T) {
	a := testApp(t, fakeChildBinary(t))
	writeShelfModel(t, a, "keep.gguf")
	created := saveProfileViaAPI(t, a, true, map[string]any{
		"name": "keep", "model": "keep.gguf", "port": 18416,
		"context": 2048, "gpu_layers": 5, "args": []string{"--parallel", "1"}, "env": map[string]string{"A": "b"},
	})
	putRec := request(t, a, "PUT", "/api/server-profiles/"+created.ID, profileBody(t, false, map[string]any{
		"name": "keep-renamed", "model": "keep.gguf", "port": 18417,
		"context": 3072, "gpu_layers": 6, "args": []string{}, "env": map[string]string{},
	}))
	if putRec.Code != 200 {
		t.Fatalf("update = %d %s", putRec.Code, putRec.Body.String())
	}
	dir := filepath.Dir(a.data)
	a.Close()

	b := appOn(t, dir, fakeChildBinary(t))
	reloaded, ok := findProfile(t, getState(t, b), "keep-renamed")
	if !ok {
		t.Fatalf("profile lost across restart: %+v", getState(t, b).ServerProfiles)
	}
	if reloaded.ID != created.ID || reloaded.Autostart {
		t.Fatalf("identity or preference lost: %+v", reloaded)
	}
	if reloaded.Launch.Port != 18417 || reloaded.Launch.Context != 3072 || reloaded.Launch.GPULayers != 6 {
		t.Fatalf("edited document lost: %+v", reloaded.Launch)
	}
	if len(reloaded.Launch.Args) != 0 || len(reloaded.Launch.Env) != 0 {
		t.Fatalf("cleared collections did not persist: %+v", reloaded.Launch)
	}
}

func TestProfileInputRejections(t *testing.T) {
	a := testApp(t, fakeChildBinary(t))
	writeShelfModel(t, a, "input.gguf")
	id := saveProfileViaAPI(t, a, false, map[string]any{
		"name": "target", "model": "input.gguf", "port": 18418,
		"context": 2048, "gpu_layers": 0, "args": []string{}, "env": map[string]string{},
	}).ID
	cases := []struct {
		name, method, path, body, want string
	}{
		{"create malformed json", "POST", "/api/server-profiles", `{"autostart":`, "eof"},
		{"create launch-only autostart", "POST", "/api/server-profiles",
			`{"autostart":false,"launch":{"model":"input.gguf","port":18419,"autostart":true,"args":[],"env":{}}}`, "launch-request fields"},
		{"create launch-only profile_id", "POST", "/api/server-profiles",
			`{"autostart":false,"launch":{"model":"input.gguf","port":18419,"profile_id":"x","args":[],"env":{}}}`, "launch-request fields"},
		{"create comma name", "POST", "/api/server-profiles",
			profileBody(t, false, map[string]any{"model": "input.gguf", "name": "a,b", "port": 18419}), "commas"},
		{"create tiny cache cap", "POST", "/api/server-profiles",
			profileBody(t, false, map[string]any{"model": "input.gguf", "port": 18419,
				"prompt_cache": map[string]any{"enabled": true, "min_reuse_tokens": -1}}), "negative"},
		{"update malformed json", "PUT", "/api/server-profiles/" + id, `nope`, "invalid character"},
		{"update missing model", "PUT", "/api/server-profiles/" + id,
			profileBody(t, false, map[string]any{"name": "target", "port": 18418}), "model is required"},
		{"autostart malformed json", "POST", "/api/server-profiles/" + id + "/autostart", `{oops`, "invalid character"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := request(t, a, c.method, c.path, c.body)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d %s, want 400", rec.Code, rec.Body.String())
			}
			if !strings.Contains(strings.ToLower(rec.Body.String()), c.want) {
				t.Fatalf("body = %s, want substring %q", rec.Body.String(), c.want)
			}
		})
	}
	// Rejected writes left the stored document untouched.
	kept, ok := findProfile(t, getState(t, a), "target")
	if !ok || kept.Launch.Port != 18418 || kept.Autostart {
		t.Fatalf("rejected updates changed the profile: %+v %v", kept, ok)
	}
}

func TestCreateProfileDefaultsNameAndCollections(t *testing.T) {
	a := testApp(t, fakeChildBinary(t))
	// No shelf file is required: saving describes intent, launching checks.
	profile := saveProfileViaAPI(t, a, false, map[string]any{
		"model": "plain.gguf", "port": 18433, "context": 512, "gpu_layers": 0,
	})
	if profile.Name != "plain" {
		t.Fatalf("default name = %q, want the model stem", profile.Name)
	}
	if profile.Launch.Args == nil || profile.Launch.Env == nil {
		t.Fatalf("collections not defaulted: args=%v env=%v", profile.Launch.Args, profile.Launch.Env)
	}
}

func TestLaunchStartupFieldRejections(t *testing.T) {
	a := testApp(t, fakeChildBinary(t))
	id := saveProfileViaAPI(t, a, false, map[string]any{
		"name": "solo", "model": "solo.gguf", "port": 18434,
		"context": 512, "gpu_layers": 0, "args": []string{}, "env": map[string]string{},
	}).ID
	cases := []struct {
		name, body, want string
	}{
		{"empty profile id", `{"model":"solo.gguf","port":18435,"profile_id":""}`, "profile_id must not be empty"},
		{"target without preference", fmt.Sprintf(`{"model":"solo.gguf","port":18435,"profile_id":%q}`, id), "autostart preference is required"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := request(t, a, "POST", "/api/runs", c.body)
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), c.want) {
				t.Fatalf("launch with broken startup fields = %d %s", rec.Code, rec.Body.String())
			}
		})
	}
	if len(getState(t, a).Runs) != 0 {
		t.Fatal("a rejected startup intent must never spawn a child")
	}
}

func TestAutostartLaunchWithoutNameSavesDefaultName(t *testing.T) {
	a := testApp(t, fakeChildBinary(t))
	writeShelfModel(t, a, "stem.gguf")
	rec := request(t, a, "POST", "/api/runs", launchBody(t, map[string]any{
		"model": "stem.gguf", "port": 18436, "context": 2048, "autostart": true,
	}))
	if rec.Code != 201 {
		t.Fatalf("launch = %d %s", rec.Code, rec.Body.String())
	}
	var run api.Run
	if err := json.Unmarshal(rec.Body.Bytes(), &run); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { request(t, a, "POST", "/api/runs/"+run.ID+"/stop", "{}") })
	if run.Startup == nil || !run.Startup.Saved {
		t.Fatalf("startup result = %+v", run.Startup)
	}
	profile, ok := findProfile(t, getState(t, a), "stem")
	if !ok || profile.ID != run.Startup.ProfileID {
		t.Fatalf("profile not saved under the default model name: %+v %v", profile, ok)
	}
}

func TestLaunchTargetingProfileWithAnotherProfilesName(t *testing.T) {
	a := testApp(t, fakeChildBinary(t))
	writeShelfModel(t, a, "two.gguf")
	p1 := saveProfileViaAPI(t, a, false, map[string]any{
		"name": "p1", "model": "two.gguf", "port": 18424,
		"context": 512, "gpu_layers": 0, "args": []string{}, "env": map[string]string{},
	})
	saveProfileViaAPI(t, a, false, map[string]any{
		"name": "p2", "model": "two.gguf", "port": 18425,
		"context": 512, "gpu_layers": 0, "args": []string{}, "env": map[string]string{},
	})
	rec := request(t, a, "POST", "/api/runs", launchBody(t, map[string]any{
		"name": "p2", "model": "two.gguf", "port": 18426, "context": 2048,
		"autostart": true, "profile_id": p1.ID,
	}))
	if rec.Code != 201 {
		t.Fatalf("launch = %d %s", rec.Code, rec.Body.String())
	}
	var run api.Run
	if err := json.Unmarshal(rec.Body.Bytes(), &run); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { request(t, a, "POST", "/api/runs/"+run.ID+"/stop", "{}") })
	// The child still launches, but the stolen name is refused as a save.
	if run.Startup == nil || run.Startup.Saved ||
		!strings.Contains(run.Startup.Error, "already uses the model name p2") {
		t.Fatalf("startup result = %+v", run.Startup)
	}
	if p, _ := findProfile(t, getState(t, a), "p2"); p.Autostart {
		t.Fatal("the refused save still enabled autostart on the claiming profile")
	}
	if p, _ := findProfile(t, getState(t, a), "p1"); p.Autostart {
		t.Fatal("the refused save still enabled autostart on the targeted profile")
	}
}

func TestProfileNameConstraintRaceSurfacesFromStore(t *testing.T) {
	a := testApp(t, fakeChildBinary(t))
	writeShelfModel(t, a, "ghost.gguf")
	// A row planted straight into the database is invisible to the working
	// set: the UNIQUE constraint is the last line of defense, and it must
	// surface as the typed conflict through both write paths.
	if err := store.SaveServerProfile(a.db, store.ServerProfile{
		ID: "ghost1", APIName: "ghost", Model: "else.gguf",
		SpecJSON: `{"name":"ghost","model":"else.gguf","context":512,"gpu_layers":0,"port":18422,"args":[],"env":{}}`,
		Created:  time.Now().UTC(),
		Updated:  time.Now().UTC(),
		Mode:     store.ModeInherit,
	}); err != nil {
		t.Fatal(err)
	}
	rec := request(t, a, "POST", "/api/server-profiles", profileBody(t, false, map[string]any{
		"name": "ghost", "model": "ghost.gguf", "port": 18421,
		"context": 2048, "gpu_layers": 0, "args": []string{}, "env": map[string]string{},
	}))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "already uses that API model name") {
		t.Fatalf("create over a hidden row: %d %s", rec.Code, rec.Body.String())
	}

	launchRec := request(t, a, "POST", "/api/runs", launchBody(t, map[string]any{
		"name": "ghost", "model": "ghost.gguf", "port": 18423, "context": 2048, "autostart": true,
	}))
	if launchRec.Code != 201 {
		t.Fatalf("launch = %d %s", launchRec.Code, launchRec.Body.String())
	}
	var run api.Run
	if err := json.Unmarshal(launchRec.Body.Bytes(), &run); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { request(t, a, "POST", "/api/runs/"+run.ID+"/stop", "{}") })
	if run.Startup == nil || run.Startup.Saved ||
		!strings.Contains(run.Startup.Error, "already uses that API model name") {
		t.Fatalf("startup result over a hidden row = %+v", run.Startup)
	}
}

func TestProfileStoreFailuresSurfaceAndRollBack(t *testing.T) {
	a := testApp(t, fakeChildBinary(t))
	writeShelfModel(t, a, "broken.gguf")
	created := saveProfileViaAPI(t, a, true, map[string]any{
		"name": "broken", "model": "broken.gguf", "port": 18420,
		"context": 2048, "gpu_layers": 0, "args": []string{}, "env": map[string]string{},
	})

	// A row that vanished under the working set makes every preference write
	// report failure explicitly — no panic, no silent success.
	if _, err := store.DeleteServerProfile(a.db, created.ID); err != nil {
		t.Fatal(err)
	}
	rec := request(t, a, "POST", "/api/server-profiles/"+created.ID+"/autostart", `{"enabled": false}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "could not save the autostart preference") {
		t.Fatalf("toggle over a vanished row: %d %s", rec.Code, rec.Body.String())
	}
	launchRec := request(t, a, "POST", "/api/runs", launchBody(t, map[string]any{
		"name": "broken", "model": "broken.gguf", "port": 18420, "context": 2048,
		"autostart": false, "profile_id": created.ID,
	}))
	if launchRec.Code != 201 {
		t.Fatalf("targeted launch: %d %s", launchRec.Code, launchRec.Body.String())
	}
	var run api.Run
	if err := json.Unmarshal(launchRec.Body.Bytes(), &run); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { request(t, a, "POST", "/api/runs/"+run.ID+"/stop", "{}") })
	if run.Startup == nil || run.Startup.Saved ||
		run.Startup.Error != "autostart preference could not be saved" {
		t.Fatalf("startup result over a vanished row = %+v", run.Startup)
	}

	// A broken table fails saves and deletes; the working set keeps the last
	// durable state instead of drifting ahead of the database.
	if _, err := a.db.Exec(`DROP TABLE server_profiles`); err != nil {
		t.Fatal(err)
	}
	rec = request(t, a, "PUT", "/api/server-profiles/"+created.ID, profileBody(t, false, map[string]any{
		"name": "renamed", "model": "broken.gguf", "port": 18421,
		"context": 2048, "gpu_layers": 0, "args": []string{}, "env": map[string]string{},
	}))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "could not save the server profile") {
		t.Fatalf("update over a broken table: %d %s", rec.Code, rec.Body.String())
	}
	kept, ok := findProfile(t, getState(t, a), "broken")
	if !ok || !kept.Autostart {
		t.Fatalf("failed update did not roll the working set back: %+v %v", kept, ok)
	}
	rec = request(t, a, "DELETE", "/api/server-profiles/"+created.ID, "")
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "could not delete the server profile") {
		t.Fatalf("delete over a broken table: %d %s", rec.Code, rec.Body.String())
	}
}

func TestSeededProfileRowsLoadWithColumnFallbacksAndStableOrder(t *testing.T) {
	dir := t.TempDir()
	a := appOn(t, dir, fakeChildBinary(t))
	// Both rows share one creation timestamp: the id breaks the tie.
	now := time.Now().UTC().Truncate(time.Millisecond)
	for _, seed := range []struct{ id, name string }{{"bbb", "second"}, {"aaa", "first"}} {
		if err := store.SaveServerProfile(a.db, store.ServerProfile{
			ID: seed.id, APIName: seed.name, Model: "seed.gguf",
			SpecJSON: `{"context":512,"gpu_layers":0,"port":18430,"args":[],"env":{}}`,
			Created:  now,
			Updated:  now,
			Mode:     store.ModeInherit,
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
	// A document without model or name falls back to the row's own columns.
	if profiles[0].Launch.Model != "seed.gguf" || profiles[0].Launch.Name != "first" {
		t.Fatalf("column fallbacks = %+v", profiles[0].Launch)
	}
}

func TestUpdatedAbsoluteProfileKeepsItsMode(t *testing.T) {
	// A migrated profile (defaults_mode absolute) stays absolute through a
	// panel edit: its resolved document must keep launching as saved.
	dir := t.TempDir()
	a := appOn(t, dir, fakeChildBinary(t))
	now := time.Now().UTC()
	if err := store.SaveServerProfile(a.db, store.ServerProfile{
		ID: "mig", APIName: "legacy", Model: "old.gguf",
		SpecJSON:  `{"name":"legacy","model":"old.gguf","context":2048,"gpu_layers":7,"port":18431,"args":["--temp","0.2"],"env":{}}`,
		Autostart: false, Mode: store.ModeAbsolute, Created: now, Updated: now,
	}); err != nil {
		t.Fatal(err)
	}
	a.Close()

	b := appOn(t, dir, fakeChildBinary(t))
	rec := request(t, b, "PUT", "/api/server-profiles/mig", profileBody(t, true, map[string]any{
		"name": "legacy", "model": "old.gguf", "port": 18432,
		"context": 4096, "gpu_layers": 7, "args": []string{"--temp", "0.2"}, "env": map[string]string{},
	}))
	if rec.Code != 200 {
		t.Fatalf("edit of a migrated profile = %d %s", rec.Code, rec.Body.String())
	}
	rows, err := store.ServerProfiles(b.db)
	if err != nil || len(rows) != 1 || rows[0].Mode != store.ModeAbsolute || !rows[0].Autostart {
		t.Fatalf("mode or preference lost on edit: %+v %v", rows, err)
	}
}

func TestApplyLaunchIntentOnVanishedTargetReports(t *testing.T) {
	// The direct seam covers the race window where the profile is deleted
	// between validating the request intent and persisting it: the launch
	// stays supervised and the result explains itself.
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
