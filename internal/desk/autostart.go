package desk

// Startup autostart (issue #17, web UI autostart and profile-management
// plans): durable web-managed server profiles launch through the exact same
// validated pipeline as HTTP launches. Failures are reported per profile so
// one broken profile can never keep the manager (or its sibling profiles)
// from starting. Legacy YAML profiles are no longer a startup source: the
// cutover release rejects a profiles block at every normal entry point and
// imports it through "opentambo migrate-profiles" instead.

import (
	"log"
)

// AutostartSaved replays the durable web-UI startup opt-ins once durable
// state is loaded and stale run history has been demoted, in stable
// creation order. Each opted-in profile gets exactly one launch attempt per
// manager start through the shared validated pipeline — no crash-restart
// loop, and one failure never blocks the remaining profiles or the panel.
// The saved preference survives every failure mode, including a missing
// model file, a busy port or a child that will not come up.
func (a *App) AutostartSaved() {
	a.mu.Lock()
	var opted []*serverProfile
	for _, p := range a.serverProfilesLocked() {
		if p.autostart {
			snapshot := *p
			opted = append(opted, &snapshot)
		}
	}
	a.mu.Unlock()
	for _, saved := range opted {
		// Host defaults layer over the raw saved spec, exactly once per
		// start: profiles store the operator's own settings, not merged
		// ones. Migrated legacy profiles carry their complete resolved
		// document (defaults_mode absolute) and launch exactly as saved.
		spec := saved.launch
		if !saved.absolute {
			spec = a.applyLaunchDefaults(spec)
		}
		run, err := a.launchResolved(spec)
		if err != nil {
			log.Printf("autostart: saved profile %s failed to launch: %v (the startup preference is kept)", saved.apiName, err)
			continue
		}
		log.Printf("autostart: saved profile %s launched as run %s on port %d", saved.apiName, run.ID, run.Launch.Port)
	}
}

// launchProfileSnapshot launches one saved profile on demand through the
// shared pipeline without modifying the stored document.
func (a *App) launchProfileSnapshot(saved *serverProfile) (*Run, error) {
	spec := saved.launch
	if !saved.absolute {
		spec = a.applyLaunchDefaults(spec)
	}
	return a.launchResolved(spec)
}
