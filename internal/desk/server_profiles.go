package desk

// Saved server profiles (web UI model autostart): durable launch documents
// plus the operator's startup preference. Profiles are saved launch intent,
// not processes: deleting or editing one never touches a running child, and
// a launch that succeeded while its profile save failed stays supervised.
// Rows live in SQLite through internal/desk/store; this file translates
// between store rows and wire records and owns the in-memory working set.

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/ekelhala/opentambo/internal/desk/api"
	"github.com/ekelhala/opentambo/internal/desk/store"
)

// serverProfile is one saved server definition in the working set. The
// launch document is the raw client spec with request-only startup fields
// stripped, so host defaults apply exactly once per launch, never twice.
// absolute marks profiles imported from legacy YAML: their document already
// carries the complete resolved specification and launches as saved.
type serverProfile struct {
	id        string
	apiName   string
	created   time.Time
	updated   time.Time
	autostart bool
	absolute  bool
	launch    api.Launch
}

func (p *serverProfile) wire() api.ServerProfile {
	launch := p.launch
	launch.Autostart, launch.ProfileID = nil, nil // request intent is never saved state
	return api.ServerProfile{ID: p.id, Name: p.apiName, Autostart: p.autostart, Launch: launch}
}

func serverProfileFromRow(row store.ServerProfile) (*serverProfile, error) {
	var launch api.Launch
	if err := json.Unmarshal([]byte(row.SpecJSON), &launch); err != nil {
		return nil, fmt.Errorf("launch document: %w", err)
	}
	launch.Autostart, launch.ProfileID = nil, nil
	if launch.Model == "" {
		launch.Model = row.Model
	}
	if strings.TrimSpace(launch.Name) == "" {
		launch.Name = row.APIName
	}
	var absolute bool
	switch row.Mode {
	case "", store.ModeInherit:
	case store.ModeAbsolute:
		absolute = true
	default:
		return nil, fmt.Errorf("unknown defaults mode %q", row.Mode)
	}
	return &serverProfile{id: row.ID, apiName: row.APIName, created: row.Created, updated: row.Updated, autostart: row.Autostart, absolute: absolute, launch: launch}, nil
}

func (p *serverProfile) row() store.ServerProfile {
	profile := p.wire()
	mode := store.ModeInherit
	if p.absolute {
		mode = store.ModeAbsolute
	}
	// A Launch document is strings, numbers and a string map: encoding it
	// cannot fail, so the marshal error is structurally ignored.
	encoded, _ := json.Marshal(profile.Launch)
	return store.ServerProfile{
		ID: p.id, APIName: p.apiName, Model: profile.Launch.Model,
		SpecJSON: string(encoded), Autostart: p.autostart, Mode: mode,
		Created: p.created, Updated: p.updated,
	}
}

// loadServerProfiles repopulates the saved-profile working set at startup.
func (a *App) loadServerProfiles() error {
	rows, err := store.ServerProfiles(a.db)
	if err != nil {
		return fmt.Errorf("read server profiles: %w", err)
	}
	for _, row := range rows {
		profile, err := serverProfileFromRow(row)
		if err != nil {
			return fmt.Errorf("read server profile %s: %w", row.ID, err)
		}
		a.serverProfiles[profile.id] = profile
	}
	return nil
}

// serverProfilesLocked returns the working set in stable creation order.
// Caller holds a.mu.
func (a *App) serverProfilesLocked() []*serverProfile {
	out := make([]*serverProfile, 0, len(a.serverProfiles))
	for _, p := range a.serverProfiles {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].created.Equal(out[j].created) {
			return out[i].id < out[j].id
		}
		return out[i].created.Before(out[j].created)
	})
	return out
}

// serverProfilesView projects the working set in stable creation order.
// Caller holds a.mu.
func (a *App) serverProfilesView() []api.ServerProfile {
	profiles := a.serverProfilesLocked()
	out := make([]api.ServerProfile, 0, len(profiles))
	for _, p := range profiles {
		out = append(out, p.wire())
	}
	return out
}

// byName returns the saved profile claiming an API model name; caller holds a.mu.
func (a *App) profileByName(name string) *serverProfile {
	for _, p := range a.serverProfiles {
		if p.apiName == name {
			return p
		}
	}
	return nil
}

// launchIntent is the parsed startup preference carried by a launch request.
type launchIntent struct {
	profileID string // explicit target, "" when the request named none
	autostart bool
	hasFlag   bool
}

// parseLaunchIntent validates the request-only startup fields before any
// process spawns. A request naming an unknown profile is rejected outright;
// a launch without startup fields carries no intent and never touches saved
// profiles, existing or new.
func (a *App) parseLaunchIntent(spec api.Launch) (*launchIntent, error) {
	intent := &launchIntent{}
	if spec.ProfileID != nil {
		id := strings.TrimSpace(*spec.ProfileID)
		if id == "" {
			return nil, errors.New("profile_id must not be empty")
		}
		a.mu.Lock()
		_, known := a.serverProfiles[id]
		a.mu.Unlock()
		if !known {
			return nil, fmt.Errorf("no saved server profile with id %s", id)
		}
		intent.profileID = id
	}
	if spec.Autostart != nil {
		intent.hasFlag = true
		intent.autostart = *spec.Autostart
	}
	if !intent.hasFlag && intent.profileID == "" {
		return nil, nil
	}
	if !intent.hasFlag {
		return nil, errors.New("an autostart preference is required when targeting a server profile")
	}
	if !intent.autostart && intent.profileID == "" {
		// Nothing to turn off: an ad hoc opt-out must not silently clear a
		// same-named profile the operator never targeted.
		return nil, nil
	}
	return intent, nil
}

// applyLaunchIntent persists the startup preference after the spawn already
// succeeded. It never fails the launch: storage trouble lands in the
// returned StartupResult (and the run's error note), and the previously
// saved profile is kept untouched. Caller must not hold a.mu.
func (a *App) applyLaunchIntent(intent *launchIntent, spec api.Launch) *api.StartupResult {
	name := strings.TrimSpace(spec.Name)
	if name == "" {
		name = defaultModelName(spec.Model)
	}
	a.mu.Lock()
	defer a.mu.Unlock()

	target := (*serverProfile)(nil)
	if intent.profileID != "" {
		target = a.serverProfiles[intent.profileID]
		if target == nil {
			return &api.StartupResult{Saved: false, Error: "the targeted server profile no longer exists"}
		}
	} else {
		target = a.profileByName(name)
	}

	if !intent.autostart {
		// Explicit off: clear the preference, keep the saved launch document.
		if target.autostart {
			ok, err := store.SetServerProfileAutostart(a.db, target.id, false, time.Now().UTC())
			if err != nil || !ok {
				return &api.StartupResult{Saved: false, ProfileID: target.id, Error: startupSaveMessage(err)}
			}
			target.autostart = false
			target.updated = time.Now().UTC()
		}
		return &api.StartupResult{Saved: true, ProfileID: target.id}
	}

	if other := a.profileByName(name); other != nil && other != target {
		return &api.StartupResult{Saved: false, Error: fmt.Sprintf("server profile %s already uses the model name %s", other.id, name)}
	}
	now := time.Now().UTC()
	isNew := target == nil
	if isNew {
		target = &serverProfile{id: id(), created: now}
	}
	previous := *target
	target.apiName = name
	target.autostart = true
	target.updated = now
	target.launch = spec
	target.launch.Name = name // the saved document always carries the resolved API model name
	if err := store.SaveServerProfile(a.db, target.row()); err != nil {
		*target = previous // keep the last durable state in the working set
		if errors.Is(err, store.ErrProfileNameConflict) {
			return &api.StartupResult{Saved: false, Error: err.Error()}
		}
		return &api.StartupResult{Saved: false, Error: startupSaveMessage(err)}
	}
	if isNew {
		a.serverProfiles[target.id] = target
	}
	return &api.StartupResult{Saved: true, ProfileID: target.id}
}

func startupSaveMessage(err error) string {
	if err == nil {
		return "autostart preference could not be saved"
	}
	return "autostart preference could not be saved: " + err.Error()
}

// setServerProfileAutostart turns the startup preference on or off without
// starting, stopping or relaunching anything, including for profiles whose
// model file is currently unavailable. The contract requires "enabled", so
// an absent field is rejected rather than silently read as false.
func (a *App) setServerProfileAutostart(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Enabled *bool `json:"enabled"`
	}
	if err := decode(w, r, &body); err != nil {
		fail(w, err)
		return
	}
	if body.Enabled == nil {
		fail(w, errors.New("enabled is required"))
		return
	}
	pref := api.AutostartPreference{Enabled: *body.Enabled}
	profileID := r.PathValue("id")
	a.mu.Lock()
	defer a.mu.Unlock()
	profile := a.serverProfiles[profileID]
	if profile == nil {
		jsonError(w, http.StatusNotFound, "no such server profile")
		return
	}
	if profile.autostart != pref.Enabled {
		ok, err := store.SetServerProfileAutostart(a.db, profile.id, pref.Enabled, time.Now().UTC())
		if err != nil || !ok {
			fail(w, fmt.Errorf("could not save the autostart preference: %v", err))
			return
		}
		profile.autostart = pref.Enabled
		profile.updated = time.Now().UTC()
	}
	respond(w, 200, profile.wire())
}

// --- profile management (web-managed server profiles cutover) ---

// decodeServerProfileInput decodes the create/update body and rejects
// launch-request-only fields inside the saved document: the envelope
// carries the startup preference, not the launch.
func decodeServerProfileInput(w http.ResponseWriter, r *http.Request) (api.ServerProfileInput, bool) {
	var body api.ServerProfileInput
	if err := decode(w, r, &body); err != nil {
		fail(w, err)
		return body, false
	}
	if body.Launch.Autostart != nil || body.Launch.ProfileID != nil {
		fail(w, errors.New("autostart and profile_id are launch-request fields; a saved document takes its preference from the top level"))
		return body, false
	}
	return body, true
}

// normalizeProfileLaunch completes and checks a saved launch document
// without requiring the model file to exist yet: profiles for models that
// are still downloading (or temporarily missing) must stay savable,
// editable and deletable, and the launch pipeline still validates the
// model path itself at launch time.
func (a *App) normalizeProfileLaunch(spec api.Launch) (api.Launch, error) {
	if strings.TrimSpace(spec.Model) == "" {
		return spec, errors.New("model is required")
	}
	name := strings.TrimSpace(spec.Name)
	if name == "" {
		name = defaultModelName(spec.Model)
	}
	if name == "" || strings.Contains(name, ",") || strings.IndexFunc(name, unicode.IsControl) >= 0 || len(name) > 256 {
		return spec, errors.New("model name must be at most 256 characters and cannot contain commas or control characters")
	}
	spec.Name = name
	if err := parsePort(spec.Port); err != nil {
		return spec, err
	}
	if spec.Context < 0 || spec.GPULayers < 0 {
		return spec, errors.New("context must not be negative and GPU layers cannot be negative")
	}
	if err := validateOwnedArgsAndEnv(spec); err != nil {
		return spec, err
	}
	if err := a.validatePromptCache(spec.PromptCache); err != nil {
		return spec, err
	}
	if spec.Args == nil {
		spec.Args = []string{}
	}
	if spec.Env == nil {
		spec.Env = map[string]string{}
	}
	spec.Autostart, spec.ProfileID = nil, nil
	return spec, nil
}

// createServerProfile saves a server definition without spawning anything:
// nothing runs until the profile is launched on demand or by autostart.
func (a *App) createServerProfile(w http.ResponseWriter, r *http.Request) {
	body, ok := decodeServerProfileInput(w, r)
	if !ok {
		return
	}
	spec, err := a.normalizeProfileLaunch(body.Launch)
	if err != nil {
		fail(w, err)
		return
	}
	now := time.Now().UTC()
	profile := &serverProfile{id: id(), apiName: spec.Name, created: now, updated: now, autostart: body.Autostart, launch: spec}
	row := profile.row()
	a.mu.Lock()
	defer a.mu.Unlock()
	if other := a.profileByName(spec.Name); other != nil {
		jsonError(w, http.StatusConflict, store.ErrProfileNameConflict.Error())
		return
	}
	if err := store.SaveServerProfile(a.db, row); err != nil {
		fail(w, profileSaveError(err))
		return
	}
	a.serverProfiles[profile.id] = profile
	respond(w, 201, profile.wire())
}

// updateServerProfile replaces a saved document and preference. A running
// server is never stopped or relaunched: edits take effect on the next
// launch, and a profile for an unavailable model file stays editable.
func (a *App) updateServerProfile(w http.ResponseWriter, r *http.Request) {
	body, ok := decodeServerProfileInput(w, r)
	if !ok {
		return
	}
	spec, err := a.normalizeProfileLaunch(body.Launch)
	if err != nil {
		fail(w, err)
		return
	}
	profileID := r.PathValue("id")
	a.mu.Lock()
	defer a.mu.Unlock()
	profile := a.serverProfiles[profileID]
	if profile == nil {
		jsonError(w, http.StatusNotFound, "no such server profile")
		return
	}
	if other := a.profileByName(spec.Name); other != nil && other.id != profileID {
		jsonError(w, http.StatusConflict, store.ErrProfileNameConflict.Error())
		return
	}
	previous := *profile
	profile.apiName = spec.Name
	profile.autostart = body.Autostart
	profile.launch = spec
	profile.updated = time.Now().UTC()
	if err := store.SaveServerProfile(a.db, profile.row()); err != nil {
		*profile = previous // the working set keeps the last durable state
		fail(w, profileSaveError(err))
		return
	}
	respond(w, 200, profile.wire())
}

// deleteServerProfile removes the saved definition. A server launched from
// it keeps running untouched; stopping belongs to the run API.
func (a *App) deleteServerProfile(w http.ResponseWriter, r *http.Request) {
	profileID := r.PathValue("id")
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.serverProfiles[profileID] == nil {
		jsonError(w, http.StatusNotFound, "no such server profile")
		return
	}
	ok, err := store.DeleteServerProfile(a.db, profileID)
	if err != nil {
		fail(w, fmt.Errorf("could not delete the server profile: %v", err))
		return
	}
	_ = ok // already gone from disk: the working-set entry goes too either way
	delete(a.serverProfiles, profileID)
	respond(w, 200, api.RemoveResult{Removed: true})
}

// launchServerProfile launches a saved profile on demand through the same
// validated pipeline as a direct launch. The stored profile is never
// modified: preference and launch settings survive a launch unchanged.
func (a *App) launchServerProfile(w http.ResponseWriter, r *http.Request) {
	profileID := r.PathValue("id")
	a.mu.Lock()
	profile := a.serverProfiles[profileID]
	var snapshot serverProfile
	if profile != nil {
		snapshot = *profile
	}
	a.mu.Unlock()
	if profile == nil {
		jsonError(w, http.StatusNotFound, "no such server profile")
		return
	}
	run, err := a.launchProfileSnapshot(&snapshot)
	if err != nil {
		fail(w, err)
		return
	}
	respond(w, 201, run.Run)
}

func profileSaveError(err error) error {
	if errors.Is(err, store.ErrProfileNameConflict) {
		return err
	}
	return fmt.Errorf("could not save the server profile: %v", err)
}
