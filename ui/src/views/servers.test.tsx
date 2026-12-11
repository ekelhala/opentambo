import { expect, test } from 'bun:test'
import { renderToStaticMarkup } from 'react-dom/server'
import {
  buildLaunchSpec,
  cacheAdvancedFrom,
  startupIntentFields,
  startupProfileFor,
  type LaunchSpecFields,
} from '@/components/launch-dialog'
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

const viewProps = {
  onLaunchProfile: noop,
  onEditProfile: noop,
  onDeleteProfile: noop,
  onAddProfile: noop,
  onToggleAutostart: noop,
}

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

function specFields(overrides: Partial<LaunchSpecFields> = {}): LaunchSpecFields {
  return {
    name: 'smol',
    model: 'unsloth/smol.gguf',
    context: '8192',
    gpu: '0',
    port: '8080',
    args: ['--temp', '0.2'],
    env: {},
    promptCache: false,
    savedCache: undefined,
    advanced: { maxBytes: '', maxEntryBytes: '', ttlSeconds: '', minReuseTokens: '' },
    ...overrides,
  }
}

test('buildLaunchSpec normalizes numbers and the cache block', () => {
  const spec = buildLaunchSpec(specFields())
  expect(spec.context).toBe(8192)
  expect(spec.gpu_layers).toBe(0)
  expect(spec.port).toBe(8080)
  expect(spec.args).toEqual(['--temp', '0.2'])
  expect(spec.prompt_cache?.enabled).toBe(false)
  // No advanced input and nothing saved: limits stay at zero (server default).
  expect(spec.prompt_cache?.max_bytes).toBeUndefined()
})

test('buildLaunchSpec keeps saved limits and applies typed overrides', () => {
  const saved = { enabled: true, max_bytes: 4096, max_entry_bytes: 1024, ttl_seconds: 600, min_reuse_tokens: 256 }
  const kept = buildLaunchSpec(specFields({ promptCache: true, savedCache: saved }))
  expect(kept.prompt_cache).toEqual(saved)
  const edited = buildLaunchSpec(
    specFields({
      promptCache: true,
      savedCache: saved,
      advanced: { maxBytes: '8192', maxEntryBytes: '', ttlSeconds: '90', minReuseTokens: '' },
    }),
  )
  expect(edited.prompt_cache).toEqual({ ...saved, max_bytes: 8192, ttl_seconds: 90 })
})

test('cacheAdvancedFrom turns saved numbers into form text and zeroes into blanks', () => {
  expect(cacheAdvancedFrom(undefined)).toEqual({ maxBytes: '', maxEntryBytes: '', ttlSeconds: '', minReuseTokens: '' })
  expect(cacheAdvancedFrom({ enabled: true, max_bytes: 4096, ttl_seconds: 0 }).maxBytes).toBe('4096')
  expect(cacheAdvancedFrom({ enabled: true, max_bytes: 4096, ttl_seconds: 0 }).ttlSeconds).toBe('')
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
  const html = renderToStaticMarkup(
    <ServersView runs={[makeRun('smol', 'running')]} serverProfiles={[startupProfile]} {...viewProps} />,
  )
  expect(html).toContain('Saved servers')
  // The live run carrying an opted-in name shows the autostart badge.
  expect(html).toContain('autostart')
  // And the saved section shows the preference state plus the actions.
  expect(html).toContain('autostart on')
  expect(html).toContain('aria-pressed="true"')
  expect(html).toContain('Edit smol')
  expect(html).toContain('Delete smol')
  expect(html).toContain('Add saved server')
})

test('servers view keeps the management section even with nothing saved', () => {
  const html = renderToStaticMarkup(
    <ServersView runs={[makeRun('solo', 'running')]} serverProfiles={[]} {...viewProps} />,
  )
  expect(html).toContain('Saved servers')
  expect(html).toContain('Add saved server')
  // A never-saved run shows no autostart badge anywhere.
  expect(html).not.toContain('autostart on')
  expect(html).not.toContain('autostart off')
})

test('servers view shows an off badge for a saved-but-disabled profile', () => {
  const profile: ServerProfile = { id: 'p1', name: 'smol', autostart: false, launch }
  const html = renderToStaticMarkup(<ServersView runs={[]} serverProfiles={[profile]} {...viewProps} />)
  expect(html).toContain('Saved servers')
  expect(html).toContain('autostart off')
  expect(html).toContain('Enable autostart for smol')
})
