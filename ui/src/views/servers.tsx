import { useState } from 'react'
import { ChevronRightIcon } from '@/components/icons'
import { CacheBadge } from '@/components/cache-status'
import { Button } from '@/components/ui/button'
import { StatusPill } from '@/components/status-pill'
import { type Run, type ServerProfile } from '@/lib/api'
import { uptime } from '@/lib/format'
import { navigate } from '@/lib/router'
import { toast } from 'sonner'

function runRank(run: Run): number {
  return run.status === 'running' ? 0 : run.status === 'stopping' ? 1 : 2
}

function sortedRuns(runs: Run[]): Run[] {
  return [...runs].sort((a, b) => runRank(a) - runRank(b) || +new Date(b.started) - +new Date(a.started))
}

export function ServerRow({ run, startup }: { run: Run; startup?: boolean }) {
  return (
    <button onClick={() => navigate(`server/${run.id}`)} className="row-btn">
      <span className="flex w-full items-center gap-3.5">
        <StatusPill status={run.status} className="shrink-0" />
        <span className="min-w-0 grow">
          <span className="flex min-w-0 items-center gap-2 text-sm font-semibold">
            <span className="mono min-w-0 truncate">{run.launch.name}</span>
            <span className="num max-sm:hidden rounded-[var(--t-r-1)] border border-[var(--t-line)] bg-[var(--t-bg-deep)] px-1.5 py-0.5 text-xs text-[var(--t-text-2)]">
              :{run.launch.port}
            </span>
            {startup && <span className="badge badge-ok shrink-0">autostart</span>}
            <span className="max-sm:hidden">
              <CacheBadge cache={run.cache} />
            </span>
          </span>
          <span className="mono mt-0.5 flex flex-wrap gap-x-3.5 gap-y-0.5 text-xs text-[var(--t-text-3)]">
            <span className="truncate">{run.launch.model}</span>
            <span className="shrink-0">ctx {run.launch.context.toLocaleString()}</span>
            {run.pid ? <span className="shrink-0">pid {run.pid}</span> : null}
          </span>
        </span>
        <span className="num max-sm:hidden shrink-0 text-right text-xs text-[var(--t-text-3)]">
          {uptime(run.started, run.ended)}
        </span>
        <ChevronRightIcon className="size-4 shrink-0 text-[var(--t-text-3)]" />
      </span>
    </button>
  )
}

export function ServersView({
  runs,
  serverProfiles,
  onLaunchProfile,
  onToggleAutostart,
}: {
  runs: Run[]
  serverProfiles: ServerProfile[]
  onLaunchProfile: (profile: ServerProfile) => void
  onToggleAutostart: (profile: ServerProfile, enabled: boolean) => Promise<void> | void
}) {
  // The API model names an opted-in startup profile claims; a live run with
  // one of these names shows its autostart badge.
  const optedIn = new Set(serverProfiles.filter((profile) => profile.autostart).map((profile) => profile.name))
  const sortedProfiles = [...serverProfiles].sort((a, b) => a.name.localeCompare(b.name))
  return (
    <div>
      <h2 className="pane-title">Servers</h2>
      <p className="pane-lede">Your binary, your arguments, exactly as launched.</p>
      <div className="grid grid-cols-[minmax(0,1fr)] gap-2.5">
        {sortedRuns(runs).map((run) => (
          <ServerRow key={run.id} run={run} startup={optedIn.has(run.launch.name)} />
        ))}
        {!runs.length && (
          <p className="border border-dashed border-[var(--t-line)] py-10 text-center text-sm text-[var(--t-text-2)]">
            Nothing managed yet. Pick a model and launch a server.
          </p>
        )}
      </div>
      <StartupServers
        profiles={sortedProfiles}
        onLaunchProfile={onLaunchProfile}
        onToggleAutostart={onToggleAutostart}
      />
    </div>
  )
}

function StartupServers({
  profiles,
  onLaunchProfile,
  onToggleAutostart,
}: {
  profiles: ServerProfile[]
  onLaunchProfile: (profile: ServerProfile) => void
  onToggleAutostart: (profile: ServerProfile, enabled: boolean) => Promise<void> | void
}) {
  if (!profiles.length) return null
  return (
    <section className="mt-6">
      <h3 className="pane-title">Saved servers</h3>
      <p className="pane-lede">
        Launch settings you have kept. Ones set to <strong>start when OpenTambo starts</strong> relaunch automatically
        after a restart or reboot; toggling is saved on its own and never stops a running server.
      </p>
      <div className="grid grid-cols-[minmax(0,1fr)] gap-2.5">
        {profiles.map((profile) => (
          <StartupServerRow
            key={profile.id}
            profile={profile}
            onLaunch={onLaunchProfile}
            onToggle={onToggleAutostart}
          />
        ))}
      </div>
    </section>
  )
}

function StartupServerRow({
  profile,
  onLaunch,
  onToggle,
}: {
  profile: ServerProfile
  onLaunch: (profile: ServerProfile) => void
  onToggle: (profile: ServerProfile, enabled: boolean) => Promise<void> | void
}) {
  const [busy, setBusy] = useState(false)
  return (
    <div className="flex items-center gap-3.5 rounded-[var(--t-r-2)] border border-[var(--t-line)] px-3.5 py-2.5">
      <button
        className="shrink-0 cursor-pointer border-0 bg-transparent p-0"
        aria-pressed={profile.autostart}
        aria-label={`${profile.autostart ? 'Disable' : 'Enable'} autostart for ${profile.name}`}
        disabled={busy}
        onClick={async () => {
          setBusy(true)
          try {
            await onToggle(profile, !profile.autostart)
          } catch (error) {
            toast.error(error instanceof Error ? error.message : String(error))
          } finally {
            setBusy(false)
          }
        }}
      >
        <span className={profile.autostart ? 'badge badge-ok' : 'badge badge-idle'}>
          {profile.autostart ? 'autostart on' : 'autostart off'}
        </span>
      </button>
      <span className="min-w-0 grow">
        <span className="flex min-w-0 items-center gap-2 text-sm font-semibold">
          <span className="mono min-w-0 truncate">{profile.name}</span>
          <span className="num shrink-0 text-xs text-[var(--t-text-2)]">:{profile.launch.port}</span>
        </span>
        <span className="mono mt-0.5 flex min-w-0 flex-wrap gap-x-3.5 gap-y-0.5 text-xs text-[var(--t-text-3)]">
          <span className="truncate">{profile.launch.model}</span>
          <span className="shrink-0">ctx {profile.launch.context.toLocaleString()}</span>
          <span className="shrink-0">gpu {profile.launch.gpu_layers}</span>
        </span>
      </span>
      <Button variant="secondary" size="sm" className="shrink-0" onClick={() => onLaunch(profile)}>
        <ChevronRightIcon /> Launch
      </Button>
    </div>
  )
}
