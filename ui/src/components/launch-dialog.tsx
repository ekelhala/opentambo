import { useState } from 'react'
import { PlayIcon, SaveIcon } from '@/components/icons'
import { Button } from '@/components/ui/button'
import { Dialog, DialogContent, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { api, type Launch, type PromptCacheSpec, type Run, type ServerProfile, type State } from '@/lib/api'
import { bytes, modelStem, shellQuote } from '@/lib/format'
import { toast } from 'sonner'

export interface LaunchDraft {
  model?: string
  launch?: Launch
  /** Explicitly selected saved server profile: prefill and startup state come from it. */
  startupProfileId?: string
  /** Open the form as a profile editor: saves the definition without spawning anything. */
  profileMode?: 'create' | 'edit'
}

/** The explicitly selected saved server profile for a dialog draft, if any.
 *  Last-used settings and historical launches never inherit a startup
 *  profile: only a direct selection pre-fills and pre-checks autostart. */
export function startupProfileFor(state: State, draft: LaunchDraft): ServerProfile | undefined {
  if (!draft.startupProfileId) return undefined
  return state.server_profiles.find((profile) => profile.id === draft.startupProfileId)
}

/** The startup intent sent with a launch. Absent unless a profile is
 *  targeted or the operator opted in, so ad hoc launches leave saved
 *  profiles exactly as they were. */
export function startupIntentFields(
  startupProfile: ServerProfile | undefined,
  autostart: boolean,
): Pick<Launch, 'profile_id' | 'autostart'> {
  if (!startupProfile && !autostart) return {}
  return { ...(startupProfile ? { profile_id: startupProfile.id } : {}), autostart }
}

/** Advanced prompt-cache inputs as raw form text; empty keeps the saved
 *  value (or the server default when none was ever set). */
export interface CacheAdvancedDraft {
  maxBytes: string
  maxEntryBytes: string
  ttlSeconds: string
  minReuseTokens: string
}

export function cacheAdvancedFrom(saved: PromptCacheSpec | undefined): CacheAdvancedDraft {
  return {
    maxBytes: textOf(saved?.max_bytes),
    maxEntryBytes: textOf(saved?.max_entry_bytes),
    ttlSeconds: textOf(saved?.ttl_seconds),
    minReuseTokens: textOf(saved?.min_reuse_tokens),
  }
}

function textOf(value: number | undefined): string {
  return value ? String(value) : ''
}

function advancedCache(advanced: CacheAdvancedDraft): Partial<PromptCacheSpec> {
  return {
    ...(advanced.maxBytes.trim() ? { max_bytes: Number(advanced.maxBytes) } : {}),
    ...(advanced.maxEntryBytes.trim() ? { max_entry_bytes: Number(advanced.maxEntryBytes) } : {}),
    ...(advanced.ttlSeconds.trim() ? { ttl_seconds: Number(advanced.ttlSeconds) } : {}),
    ...(advanced.minReuseTokens.trim() ? { min_reuse_tokens: Number(advanced.minReuseTokens) } : {}),
  }
}

export interface LaunchSpecFields {
  name: string
  model: string
  context: string
  gpu: string
  port: string
  args: string[]
  env: Record<string, string>
  promptCache: boolean
  savedCache: PromptCacheSpec | undefined
  advanced: CacheAdvancedDraft
}

/** The launch document both the launch request and the saved profile carry. */
export function buildLaunchSpec(f: LaunchSpecFields): Launch {
  return {
    name: f.name,
    model: f.model,
    context: Number(f.context),
    gpu_layers: Number(f.gpu),
    port: Number(f.port),
    args: f.args,
    env: f.env,
    prompt_cache: { ...f.savedCache, enabled: f.promptCache, ...advancedCache(f.advanced) },
  }
}

interface ModelOption {
  primary: string
  repo: string
  label: string
  size: number
  shards: number
}

/** Launchable options from the catalog: one per repository + quantization.
 *  The system resolves which file (the first shard) actually runs. */
function modelOptions(state: State): ModelOption[] {
  return state.catalog.flatMap((model) =>
    model.quantizations
      .filter((quant) => !quant.projection)
      .map((quant) => ({
        primary: quant.primary,
        repo: model.repo,
        label: quant.label || quant.family || 'default',
        size: quant.size,
        shards: quant.shards,
      })),
  )
}

export function LaunchDialog({
  state,
  draft,
  onClose,
  onLaunched,
}: {
  state: State
  draft: LaunchDraft
  onClose: () => void
  onLaunched: () => void
}) {
  const startupProfile = startupProfileFor(state, draft)
  const saving = draft.profileMode !== undefined
  // An explicitly selected startup profile wins; last-used settings and
  // historical launches never inherit another profile's startup preference.
  const profile = startupProfile?.launch ?? ((draft.model && state.profiles[draft.model]) || draft.launch)
  const options = modelOptions(state)
  const [model, setModel] = useState(draft.model || draft.launch?.model || startupProfile?.launch.model || '')
  const selected = options.find((option) => option.primary === model)
  const [name, setName] = useState(profile?.name || '')
  const [context, setContext] = useState(String(profile?.context ?? 8192))
  const [gpu, setGpu] = useState(String(profile?.gpu_layers ?? 99))
  const [port, setPort] = useState(String(profile?.port ?? nextPort(state)))
  const [args, setArgs] = useState((profile?.args || []).join('\n'))
  const [env, setEnv] = useState(
    Object.entries(profile?.env || {})
      .map(([k, v]) => `${k}=${v}`)
      .join('\n'),
  )
  const [promptCache, setPromptCache] = useState(Boolean(profile?.prompt_cache?.enabled))
  const [advanced, setAdvanced] = useState(cacheAdvancedFrom(profile?.prompt_cache))
  const [autostart, setAutostart] = useState(Boolean(startupProfile?.autostart))
  const [busy, setBusy] = useState(false)
  // Advanced cache settings travel with the saved document; carrying the
  // profile's values through keeps "Run again" from silently resetting them.
  const savedCache = profile?.prompt_cache

  const specArgs = args
    .split('\n')
    .map((s) => s.trim())
    .filter(Boolean)
  const specName = name.trim() || (model ? modelStem(model) : 'model')
  const command = [
    state.settings.binary,
    '--model',
    `${state.settings.models}/${model || '…'}`,
    '--ctx-size',
    context,
    '--n-gpu-layers',
    gpu,
    ...specArgs,
    '--alias',
    specName,
    '--host',
    '127.0.0.1',
    '--port',
    port,
  ]
    .map(shellQuote)
    .join(' ')

  async function submit(event: React.FormEvent) {
    event.preventDefault()
    const envMap: Record<string, string> = {}
    for (const line of env.split('\n')) {
      if (!line.trim()) continue
      const index = line.indexOf('=')
      if (index < 1) {
        toast.error('Environment must be NAME=value per line')
        return
      }
      envMap[line.slice(0, index).trim()] = line.slice(index + 1)
    }
    const spec = buildLaunchSpec({
      name: specName,
      model,
      context,
      gpu,
      port,
      args: specArgs,
      env: envMap,
      promptCache,
      savedCache,
      advanced,
    })
    setBusy(true)
    try {
      if (saving) {
        // Save (or replace) the definition; nothing is spawned here.
        if (draft.profileMode === 'edit' && startupProfile) {
          await api<ServerProfile>(`server-profiles/${encodeURIComponent(startupProfile.id)}`, 'PUT', {
            autostart,
            launch: spec,
          })
        } else {
          await api<ServerProfile>('server-profiles', 'POST', { autostart, launch: spec })
        }
        toast.success(
          autostart
            ? `${specName} saved — it will start with OpenTambo`
            : `${specName} saved — launch it any time from Servers`,
        )
      } else {
        const run = await api<Run>('runs', 'POST', { ...spec, ...startupIntentFields(startupProfile, autostart) })
        if (run.startup && !run.startup.saved) {
          toast.warning(`${specName} launched, but autostart was not saved: ${run.startup.error || 'unknown reason'}`)
        } else if (autostart) {
          toast.success(`${specName} launched — it will start again with OpenTambo`)
        } else {
          toast.success(`${specName} launched`)
        }
      }
      onLaunched()
      onClose()
    } catch (error) {
      toast.error(error instanceof Error ? error.message : String(error))
    } finally {
      setBusy(false)
    }
  }

  const title = saving ? (draft.profileMode === 'edit' ? 'Edit server' : 'Save server') : 'Launch server'
  const submitLabel = saving
    ? busy
      ? 'Saving…'
      : draft.profileMode === 'edit'
        ? 'Save changes'
        : 'Save server'
    : busy
      ? 'Launching…'
      : 'Launch'

  return (
    <Dialog open onOpenChange={(open) => !open && onClose()}>
      <DialogContent className="sm:max-w-lg">
        <DialogHeader>
          <DialogTitle className="dialog-title">{title}</DialogTitle>
          <p className="dialog-lede">
            {saving
              ? 'Saved without starting anything: the command below is exactly what runs when this server launches.'
              : 'Your binary, your arguments. The command below is exactly what runs.'}
          </p>
        </DialogHeader>
        <form onSubmit={submit} className="grid grid-cols-[minmax(0,1fr)] gap-4">
          <div className="field">
            <label htmlFor="launch-model">Model</label>
            <Select value={model} onValueChange={setModel} required>
              <SelectTrigger id="launch-model" className="w-full">
                <SelectValue placeholder="Select a downloaded model" />
              </SelectTrigger>
              <SelectContent>
                {options.map((option) => (
                  <SelectItem key={`${option.repo} ${option.label} ${option.primary}`} value={option.primary}>
                    <span className="flex min-w-0 flex-wrap items-center gap-x-2">
                      <span className="truncate">{option.repo}</span>
                      <span className="badge badge-info shrink-0">{option.label}</span>
                    </span>
                    <span className="select-item-meta">
                      {bytes(option.size)}
                      {option.shards > 1 ? ` · ${option.shards} shards` : ''}
                    </span>
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
            {selected && selected.shards > 1 && (
              <p className="f-hint">
                Split model · llama-server loads all {selected.shards} shards starting from{' '}
                <span className="mono">{selected.primary.split('/').pop()}</span>
              </p>
            )}
          </div>
          <div className="field">
            <label htmlFor="launch-name">API model name</label>
            <input
              id="launch-name"
              className="input mono"
              value={name}
              onChange={(e) => setName(e.target.value)}
              placeholder={model ? modelStem(model) : undefined}
            />
          </div>
          <div className="grid grid-cols-3 gap-3">
            <div className="field">
              <label htmlFor="launch-context">Context</label>
              <input
                id="launch-context"
                className="input num"
                type="number"
                min={1}
                required
                value={context}
                onChange={(e) => setContext(e.target.value)}
              />
            </div>
            <div className="field">
              <label htmlFor="launch-gpu">GPU layers</label>
              <input
                id="launch-gpu"
                className="input num"
                type="number"
                min={0}
                required
                value={gpu}
                onChange={(e) => setGpu(e.target.value)}
              />
            </div>
            <div className="field">
              <label htmlFor="launch-port">Port</label>
              <input
                id="launch-port"
                className="input num"
                type="number"
                min={1024}
                max={65535}
                required
                value={port}
                onChange={(e) => setPort(e.target.value)}
              />
            </div>
          </div>
          <div className="field">
            <label htmlFor="launch-args">Arguments</label>
            <textarea
              id="launch-args"
              className="textarea mono"
              rows={3}
              value={args}
              onChange={(e) => setArgs(e.target.value)}
              placeholder={'--parallel\n1\n--jinja'}
              spellCheck={false}
            />
          </div>
          <div className="field">
            <label htmlFor="launch-env">Environment</label>
            <textarea
              id="launch-env"
              className="textarea mono"
              rows={2}
              value={env}
              onChange={(e) => setEnv(e.target.value)}
              placeholder="CUDA_VISIBLE_DEVICES=0"
              spellCheck={false}
            />
          </div>
          <label className="flex items-start gap-2.5 rounded-md border border-[var(--t-border)] p-3 text-xs">
            <input
              type="checkbox"
              checked={promptCache}
              onChange={(e) => setPromptCache(e.target.checked)}
              className="mt-0.5"
            />
            <span>
              <span className="f-label">Persistent prompt cache</span>
              <p className="mt-0.5 text-[var(--t-text-2)]">
                Save and restore KV state on disk so conversations pick up where they left off, even across app switches
                and server restarts. Requests to this server run one at a time, and{' '}
                <span className="mono">--slot-save-path</span> is handled automatically.
              </p>
            </span>
          </label>
          {promptCache && (
            <div className="grid grid-cols-2 gap-3 rounded-md border border-dashed border-[var(--t-line)] p-3">
              <div className="field">
                <label htmlFor="cache-max-bytes">Namespace cap (bytes)</label>
                <input
                  id="cache-max-bytes"
                  className="input num"
                  type="number"
                  min={0}
                  value={advanced.maxBytes}
                  onChange={(e) => setAdvanced({ ...advanced, maxBytes: e.target.value })}
                  placeholder="server default"
                />
              </div>
              <div className="field">
                <label htmlFor="cache-max-entry">Entry cap (bytes)</label>
                <input
                  id="cache-max-entry"
                  className="input num"
                  type="number"
                  min={0}
                  value={advanced.maxEntryBytes}
                  onChange={(e) => setAdvanced({ ...advanced, maxEntryBytes: e.target.value })}
                  placeholder="server default"
                />
              </div>
              <div className="field">
                <label htmlFor="cache-ttl">TTL (seconds)</label>
                <input
                  id="cache-ttl"
                  className="input num"
                  type="number"
                  min={0}
                  value={advanced.ttlSeconds}
                  onChange={(e) => setAdvanced({ ...advanced, ttlSeconds: e.target.value })}
                  placeholder="server default"
                />
              </div>
              <div className="field">
                <label htmlFor="cache-min-reuse">Min reuse tokens</label>
                <input
                  id="cache-min-reuse"
                  className="input num"
                  type="number"
                  min={0}
                  value={advanced.minReuseTokens}
                  onChange={(e) => setAdvanced({ ...advanced, minReuseTokens: e.target.value })}
                  placeholder="server default"
                />
              </div>
              <p className="col-span-2 text-xs text-[var(--t-text-3)]">
                Leave a limit empty to keep the server-wide default; empty caps travel with the saved server.
              </p>
            </div>
          )}
          <label className="flex items-start gap-2.5 rounded-md border border-[var(--t-border)] p-3 text-xs">
            <input
              type="checkbox"
              checked={autostart}
              onChange={(e) => setAutostart(e.target.checked)}
              className="mt-0.5"
            />
            <span>
              <span className="f-label">Start when OpenTambo starts</span>
              <p className="mt-0.5 text-[var(--t-text-2)]">
                Launches this server again every time OpenTambo starts, including after a host reboot — one attempt per
                start. Stopping the server keeps this preference; turn it off in Servers.
              </p>
            </span>
          </label>
          <div className="field">
            <span className="f-label">Command</span>
            <pre className="well wrap">{command}</pre>
          </div>
          <DialogFooter>
            <Button type="button" variant="secondary" onClick={onClose}>
              Cancel
            </Button>
            <Button type="submit" disabled={busy || !model}>
              {saving ? <SaveIcon /> : <PlayIcon />} {submitLabel}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  )
}

function nextPort(state: State): number {
  let port = 8080
  for (const run of state.runs)
    if ((run.status === 'running' || run.status === 'stopping') && run.launch.port >= port) port = run.launch.port + 1
  return port
}
