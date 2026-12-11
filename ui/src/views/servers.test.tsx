import { expect, test } from 'bun:test'
import { renderToStaticMarkup } from 'react-dom/server'
import { startupIntentFields, startupProfileFor } from '@/components/launch-dialog'
import { ServersView } from '@/views/servers'
import type { Launch, Run, ServerProfile, State } from '@/lib/api'

const launch: Launch = {
  name: 'smol',
  model: 'unsloth/smol.gguf',
  context: 8192,
  gpu_layers: 99,
  port: 8080,
  args: [],
  env: {},
}

function makeState(overrides: Partial<State> = {}): State {
  return {
    settings: {
      models: '/models',
      binary: 'llama-server',
      parallel_downloads: 3,
      prompt_cache_defaults: {
        enabled: false,
        max_bytes: 0,
        max_entry_bytes: 0,
        ttl_seconds: 0,
        min_reuse_tokens: 0,
      },
    },
    models: [{ path: 'unsloth/smol.gguf', size: 100, modified: '2026-11-15T10:00:00Z' }],
    catalog: [
      {
        repo: 'unsloth',
        path: 'unsloth',
        size: 100,
        modified: '2026-11-15T10:00:00Z',
        quantizations: [
          {
            label: 'Q4',
            family: 'Q4',
            primary: 'unsloth/smol.gguf',
            files: [{ path: 'unsloth/smol.gguf', size: 100, modified: '2026-11-15T10:00:00Z' }],
            size: 100,
            shards: 1,
            projection: false,
          },
        ],
      },
    ],
    jobs: [],
    runs: [],
    profiles: {},
    server_profiles: [],
    ...overrides,
  }
}

const noop = () => {}

const startupProfile: ServerProfile = { id: 'p1', name: 'smol', autostart: true, launch }

test('startup selection follows only an explicit profile id', () => {
  const state = makeState({
    server_profiles: [startupProfile],
    profiles: { 'unsloth/smol.gguf': launch },
  })
  // A fresh launch and a model-driven draft pick up no startup profile.
  expect(startupProfileFor(state, {})).toBeUndefined()
  expect(startupProfileFor(state, { model: 'unsloth/smol.gguf' })).toBeUndefined()
  // Only the explicit selection resolves one, never an unrelated profile.
  expect(startupProfileFor(state, { startupProfileId: 'p1' })?.id).toBe('p1')
  expect(startupProfileFor(state, { startupProfileId: 'missing' })).toBeUndefined()
})

test('startup intent is absent for ad hoc launches and precise otherwise', () => {
  // No profile, no checkbox: the request states no startup intent at all.
  expect(startupIntentFields(undefined, false)).toEqual({})
  // Opt-in without a target creates or updates by name.
  expect(startupIntentFields(undefined, true)).toEqual({ autostart: true })
  // A targeted profile always carries its id, on and off, so the server can
  // tell an explicit opt-out from an untargeted one.
  expect(startupIntentFields(startupProfile, true)).toEqual({ profile_id: 'p1', autostart: true })
  expect(startupIntentFields(startupProfile, false)).toEqual({ profile_id: 'p1', autostart: false })
})

function makeRun(name: string, status: Run['status']): Run {
  return {
    id: `run-${name}`,
    launch: { ...launch, name },
    command: ['llama-server'],
    pid: 1,
    status,
    started: '2026-11-15T10:00:00Z',
  }
}

test('servers view renders the saved servers section and its autostart badges', () => {
  const profile: ServerProfile = { id: 'p1', name: 'smol', autostart: true, launch }
  const html = renderToStaticMarkup(
    <ServersView
      runs={[makeRun('smol', 'running')]}
      serverProfiles={[profile]}
      onLaunchProfile={noop}
      onToggleAutostart={noop}
    />,
  )
  expect(html).toContain('Saved servers')
  // The live run carrying an opted-in name shows the autostart badge.
  expect(html).toContain('autostart')
  // And the saved section shows the preference state.
  expect(html).toContain('autostart on')
})

test('servers view omits the saved section when there are no profiles', () => {
  const html = renderToStaticMarkup(
    <ServersView
      runs={[makeRun('solo', 'running')]}
      serverProfiles={[]}
      onLaunchProfile={noop}
      onToggleAutostart={noop}
    />,
  )
  expect(html).not.toContain('Saved servers')
  expect(html).not.toContain('autostart')
})

test('servers view shows an off badge for a saved-but-disabled profile', () => {
  const profile: ServerProfile = { id: 'p1', name: 'smol', autostart: false, launch }
  const html = renderToStaticMarkup(
    <ServersView runs={[]} serverProfiles={[profile]} onLaunchProfile={noop} onToggleAutostart={noop} />,
  )
  expect(html).toContain('Saved servers')
  expect(html).toContain('autostart off')
})
