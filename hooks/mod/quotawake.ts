import type { EngineInterface, On } from 'claude-code'
import type { ProjectKeyHost } from './project-key.js'
import { platformBinary } from './read.js'
import { claudeRateLimitResetAt } from './usage.js'

// When Codex work is held for quota, Purser records a wake request with the
// quota reset time; this wakes the idle session at that time so the held work
// resumes without a user message.

// The visible wake line is language-neutral (approved English master); the
// instructions ride along as hidden context.
export const QUOTA_WAKE_MARKER = '⚓ Codex quota renewed ✓'

export function quotaWakeContext(taskId: string | undefined): string {
  return `Purser submitted "${QUOTA_WAKE_MARKER}" because the Codex quota reset time has passed. Resume the Codex work that was held for quota${taskId ? ` (task ${taskId})` : ''} through normal Purser routing; do not repeat the marker line. If nothing is held, stop.`
}

type Wake = { pending: boolean; reset_at?: string; task_id?: string }

// $ cannot cross a module import, so the helper path is resolved here.
const binaryPaths = new Map<string, Promise<string>>()

async function helper($: ProjectKeyHost): Promise<string> {
  const [os, ostype, arch, hosttype] = await Promise.all([
    $.env.get('OS'), $.env.get('OSTYPE'), $.env.get('PROCESSOR_ARCHITECTURE'), $.env.get('HOSTTYPE'),
  ])
  const cacheKey = `${$.plugin.root}\0${os ?? ''}\0${ostype ?? ''}\0${arch ?? ''}\0${hosttype ?? ''}`
  let binaryPath = binaryPaths.get(cacheKey)
  if (!binaryPath) {
    binaryPath = (async () => {
      let goos = os === 'Windows_NT' ? 'windows' : /darwin/i.test(ostype ?? '') ? 'darwin' : /linux/i.test(ostype ?? '') ? 'linux' : ''
      let goarch = /^(amd64|x86_64)$/i.test(arch ?? hosttype ?? '') ? 'amd64' : /^(arm64|aarch64)$/i.test(arch ?? hosttype ?? '') ? 'arm64' : ''
      if (!goos || !goarch) {
        const uname = await $.process.run(['uname', '-s', '-m'], { timeoutMs: 1000 })
        if (uname.exitCode !== 0) throw new Error('platform detection failed')
        const [system, machine] = uname.stdout.trim().split(/\s+/)
        goos ||= /darwin/i.test(system ?? '') ? 'darwin' : /linux/i.test(system ?? '') ? 'linux' : ''
        goarch ||= /^(amd64|x86_64)$/i.test(machine ?? '') ? 'amd64' : /^(arm64|aarch64)$/i.test(machine ?? '') ? 'arm64' : ''
      }
      if (!goos || !goarch) throw new Error('unsupported platform')
      return `${$.plugin.root}/bin/${platformBinary(goos, goarch)}`
    })().catch(error => { binaryPaths.delete(cacheKey); throw error })
    binaryPaths.set(cacheKey, binaryPath)
  }
  return binaryPath
}

export async function readWake($: ProjectKeyHost, cwd: string): Promise<Wake | undefined> {
  const result = await $.process.run([await helper($), 'quota-wake', '--cwd', cwd], { cwd, timeoutMs: 10_000 })
  if (result.exitCode !== 0) return undefined
  try { return JSON.parse(result.stdout) as Wake } catch { return undefined }
}

// The reset time a timer is already set for, so each request is timed once.
let scheduledFor: string | undefined
let pendingTask: string | undefined | null = null

async function schedule($: EngineInterface, cwd: string) {
  const wake = await readWake($, cwd)
  if (!wake?.pending || !wake.reset_at || wake.reset_at === scheduledFor) return
  const resetAt = Date.parse(wake.reset_at)
  if (!Number.isFinite(resetAt)) return
  scheduledFor = wake.reset_at
  // A minute of slack so the provider has really renewed the quota.
  const delay = Math.max(0, resetAt - (await $.clock.now()) + 60_000)
  $.clock.after(delay, async () => {
    try {
      const current = await readWake($, cwd)
      if (!current?.pending || current.reset_at !== wake.reset_at) return
      pendingTask = current.task_id
      await $.prompt.submit({ text: QUOTA_WAKE_MARKER })
    } catch (error) {
      try { await $.ui.log(`Purser quota wake failed: ${String(error)}`) } catch { /* no log surface */ }
    } finally {
      scheduledFor = undefined
    }
  })
}

// Matchers keep these hooks distinct from the auto-compact ones on the same events.
export function registerQuotaWake(on: On) {
  on('prompt.submit', { text: QUOTA_WAKE_MARKER }, async ($, e, next) => {
    if (pendingTask === null || e.origin?.kind !== 'plugin') return next(e)
    const context = quotaWakeContext(pendingTask)
    pendingTask = null
    return next({ ...e, context: [...(e.context ?? []), context] })
  }).catch(($, e, next) => next(e))
  on('turn.complete', { isAborted: false }, async ($, e, next) => {
    const result = await next(e)
    if (!e.agentId) {
      try { await schedule($, await $.session.cwd()) } catch { /* no helper: nothing to wake */ }
    }
    return result
  })
}

export const CLAUDE_WAKE_MARKER = '⚓ Claude usage renewed ✓'

export function claudeWakeContext(): string {
  return `Purser submitted "${CLAUDE_WAKE_MARKER}" because the Claude usage limit reset. Resume the work interrupted by that limit from where it stopped; re-read your task notes or handoff if needed. Do not repeat the marker line. If nothing was in progress, stop.`
}

export function cancelClaudeWake() {
  claudeTimer?.cancel()
  claudeTimer = undefined
  claudeScheduledFor = undefined
}

let claudeScheduledFor: number | undefined
let claudeTimer: { cancel: () => void } | undefined

export function registerClaudeWake(on: On) {
  on('prompt.submit', { text: CLAUDE_WAKE_MARKER }, async ($, e, next) => {
    if (e.origin?.kind === 'plugin') {
      return next({ ...e, context: [...(e.context ?? []), claudeWakeContext()] })
    }
    return next(e)
  }).catch(($, e, next) => next(e))
  // Registered here because older Claude Code rejects $ passed across an import.
  on('classic.StopFailure', async ($, e, next) => {
    await scheduleClaudeWake($, e.error)
    return next(e)
  }).catch(($, e, next) => next(e))
}

async function scheduleClaudeWake($: EngineInterface, error: string) {
  if (error !== 'rate_limit') return
  try {
    const usage = await $.session.usage()
    const resetAt = claudeRateLimitResetAt(usage, await $.clock.now())
    if (resetAt === undefined || resetAt === claudeScheduledFor) return
    claudeTimer?.cancel()
    claudeTimer = undefined
    claudeScheduledFor = resetAt
    const delay = Math.max(0, resetAt - (await $.clock.now()) + 60_000)
    // This timer lives only in the session process; it will not fire if the app closes.
    claudeTimer = $.clock.after(delay, async () => {
      claudeTimer = undefined
      try { await $.prompt.submit({ text: CLAUDE_WAKE_MARKER }) }
      catch (error) {
        try { await $.ui.log(`Purser Claude usage wake failed: ${String(error)}`) } catch { /* no log surface */ }
      } finally {
        claudeScheduledFor = undefined
      }
    })
  } catch { /* No usage snapshot or timer: nothing to wake. */ }
}
