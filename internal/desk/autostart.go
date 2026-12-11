package desk

// Startup autostart (issue #17, web UI autostart plan): both sources of
// startup opt-ins — operator YAML profiles and saved web-UI server profiles
// — launch through the exact same validated pipeline as HTTP launches.
// Failures are reported per profile so one broken profile can never keep
// the manager (or its sibling profiles) from starting.

import (
	"log"
	"sort"

	"github.com/ekelhala/opentambo/internal/config"
	"github.com/ekelhala/opentambo/internal/desk/api"
)

// AutostartConfigured launches every configured profile with autostart
// enabled, in deterministic profile-name order. It is safe to call when no
// configuration file was loaded: it is then a no-op.
func (a *App) AutostartConfigured() {
	names := make([]string, 0, len(a.profilesCfg))
	for name := range a.profilesCfg {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		profile := a.profilesCfg[name]
		if !profile.Autostart {
			continue
		}
		run, err := a.launchResolved(profileLaunch(profile))
		if err != nil {
			log.Printf("autostart: profile %s failed to launch: %v", name, err)
			continue
		}
		log.Printf("autostart: profile %s launched as run %s on port %d", name, run.ID, run.Launch.Port)
	}
}

// profileLaunch converts a resolved configuration profile into a launch
// spec. Context, GPU layers, args and env already carry their inherited
// values from config resolution; the cache policy arrives fully resolved so
// per-field defaults do not re-apply at launch time.
func profileLaunch(profile config.EffectiveProfile) api.Launch {
	spec := api.Launch{
		Name:      profile.Name,
		Model:     profile.Model,
		Port:      profile.Port,
		Context:   profile.Context,
		GPULayers: profile.GPULayers,
		Args:      append([]string{}, profile.Args...),
		Env:       copyStringMap(profile.Env),
	}
	if profile.Cache.Enabled {
		spec.PromptCache = &api.PromptCache{
			Enabled:        true,
			MaxBytes:       profile.Cache.MaxNamespace,
			MaxEntryBytes:  profile.Cache.MaxEntry,
			TTLSeconds:     profile.Cache.TTLSec,
			MinReuseTokens: int(profile.Cache.MinReuseTokens),
		}
	}
	return spec
}

// AutostartSaved replays the durable web-UI startup opt-ins after
// configuration autostart has run, in stable creation order. Each opted-in
// profile gets exactly one launch attempt per manager start through the
// shared validated pipeline — no crash-restart loop, and one failure never
// blocks the remaining profiles or the panel. The saved preference survives
// every failure mode, including a missing model file, a busy port or a
// child that will not come up.
func (a *App) AutostartSaved() {
	a.mu.Lock()
	candidates := a.serverProfilesView()
	opted := make([]api.ServerProfile, 0, len(candidates))
	for _, p := range candidates {
		if p.Autostart {
			opted = append(opted, p)
		}
	}
	a.mu.Unlock()
	for _, saved := range opted {
		// Host defaults layer over the raw saved spec, exactly once per
		// start: profiles store the operator's own settings, not merged ones.
		spec := a.applyLaunchDefaults(saved.Launch)
		run, err := a.launchResolved(spec)
		if err != nil {
			log.Printf("autostart: saved profile %s failed to launch: %v (the startup preference is kept)", saved.Name, err)
			continue
		}
		log.Printf("autostart: saved profile %s launched as run %s on port %d", saved.Name, run.ID, run.Launch.Port)
	}
}
