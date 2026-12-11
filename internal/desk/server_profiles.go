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

	"github.com/ekelhala/opentambo/internal/desk/api"
	"github.com/ekelhala/opentambo/internal/desk/store"
)

// serverProfile is one saved server definition in the working set. The
// launch document is the raw client spec with request-only startup fields
// stripped, so host defaults apply exactly once per launch, never twice.
type serverProfile struct {
	id        string
	apiName   string
	created   time.Time
	updated   time.Time
	autostart bool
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
	return &serverProfile{id: row.ID, apiName: row.APIName, created: row.Created, updated: row.Updated, autostart: row.Autostart, launch: launch}, nil
}

func (p *serverProfile) row() (store.ServerProfile, error) {
	profile := p.wire()
	encoded, err := json.Marshal(profile.Launch)
	if err != nil {
		return store.ServerProfile{}, err
	}
	return store.ServerProfile{
		ID: p.id, APIName: p.apiName, Model: profile.Launch.Model,
		SpecJSON: string(encoded), Autostart: p.autostart,
		Created: p.created, Updated: p.updated,
	}, nil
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

// serverProfilesView projects the working set in stable creation order.
// Caller holds a.mu.
func (a *App) serverProfilesView() []api.ServerProfile {
	out := make([]api.ServerProfile, 0, len(a.serverProfiles))
	for _, p := range a.serverProfiles {
		out = append(out, p.wire())
	}
	sort.Slice(out, func(i, j int) bool {
		pi, pj := a.serverProfiles[out[i].ID], a.serverProfiles[out[j].ID]
		if pi.created.Equal(pj.created) {
			return pi.id < pj.id
		}
		return pi.created.Before(pj.created)
	})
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

	if other := a.profileByName(name); other != nil && other.id != targetID(target) {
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
	row, err := target.row()
	if err == nil {
		err = store.SaveServerProfile(a.db, row)
	}
	if err != nil {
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

func targetID(p *serverProfile) string {
	if p == nil {
		return ""
	}
	return p.id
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
