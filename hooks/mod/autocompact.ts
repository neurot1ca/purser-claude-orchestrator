import type { EngineInterface, On } from 'claude-code'
// At the end of a main-loop turn past the compaction advisor's threshold, compact
// the conversation instead of waiting for the user to type /compact. PreCompact
// refreshes the handoff note as it does for a typed /compact.

import { stateRoot } from './state-root.js'
import { consultTurnComplete, noteConsultPrompt } from './consultwake.js'

async function runtimeStateRoot($: EngineInterface): Promise<string | undefined> {
  const os = await $.env.get('OS')
  const [purserState, claudeConfig, home] = await Promise.all([
    $.env.get('PURSER_STATE_DIR'),
    $.env.get('CLAUDE_CONFIG_DIR'),
    os === 'Windows_NT' ? $.env.get('USERPROFILE') : $.env.get('HOME'),
  ])
  return stateRoot({ purserState, claudeConfig, home })
}

export const DEFAULT_THRESHOLD = 250_000
const RETRY_DELAYS_MS = [1_000, 3_000, 10_000]
const DEFAULT_CACHE_TTL_MS = 5 * 60_000
const LONG_CACHE_TTL_MS = 60 * 60_000
const CACHE_MARGIN_MS = 30_000
const LONG_CACHE_MARGIN_MS = 5 * 60_000
const IDLE_COMPACT_MIN_TOKENS = 100_000
const LONG_GAP_MS = 5 * 60_000

const LOG_LINES = 200
const LOAD_TRACE_TAG = Math.random().toString(36).slice(2, 8)

let inFlight = false
// The size the last main-conversation compaction left, from its own result:
// usage() cannot report it right after a /compact command.
let compactedTokens: number | undefined
let cacheTtlMs = DEFAULT_CACHE_TTL_MS
let previousTurnEnd: number | undefined
let longGapForNextTurn = false
let idle = true
let idleCompactNeedsPrompt = false
let idleTimer: { cancel: () => void } | undefined
let idleGeneration = 0
let idleTimerTokens: number | undefined
let pendingWake: string | undefined

export function sessionIsIdle(): boolean { return idle && !inFlight }

// Test isolation only; the engine keeps one module instance for the session.
export function resetAutoCompactForTests() {
  idleTimer?.cancel()
  inFlight = false
  compactedTokens = undefined
  cacheTtlMs = DEFAULT_CACHE_TTL_MS
  previousTurnEnd = undefined
  longGapForNextTurn = false
  idle = true
  idleCompactNeedsPrompt = false
  idleTimer = undefined
  idleGeneration++
  idleTimerTokens = undefined
  pendingWake = undefined
}

function dropIdleTimer($: EngineInterface, reason: string) {
  if (!idleTimer) return
  idleGeneration++
  idleTimer.cancel()
  idleTimer = undefined
  void trace($, `idle timer dropped (${idleTimerTokens ?? 'unknown'} tokens, ${reason}), TTL ${cacheTtlMs}ms`)
  idleTimerTokens = undefined
}

export function thresholdFrom(value: string | undefined): number | undefined {
  if (value === '0' || value?.toLowerCase() === 'off') return undefined
  const n = Number(value)
  return Number.isInteger(n) && n > 0 ? n : DEFAULT_THRESHOLD
}

// Keep a bounded, durable trace because $.ui.log shows nothing when a hook runs late.
async function trace($: EngineInterface, text: string) {
  try {
    const stamp = new Date(await $.clock.now()).toISOString()
    const root = await runtimeStateRoot($)
    if (root) {
      const path = `${root.replace(/[\\/]+$/, '')}/auto-compact.log`
      let session = LOAD_TRACE_TAG
      try { session = String(await $.session.id()).slice(0, 8) || LOAD_TRACE_TAG } catch { /* use the per-load tag */ }
      let history = ''
      try { history = await $.fs.read(path) } catch { /* first trace */ }
      const lines = history.split(/\r?\n/).filter(Boolean)
      lines.push(`${stamp} [${session}] ${text}`)
      await $.fs.write(path, `${lines.slice(-LOG_LINES).join('\n')}\n`)
    }
  } catch { /* logging must not affect the turn */ }
}

// Off unless /purser:init recorded the user's yes in the shared state root.
export async function optedIn($: EngineInterface): Promise<boolean> {
  try {
    const root = await runtimeStateRoot($)
    return root !== undefined && JSON.parse(await $.fs.read(`${root.replace(/[\\/]+$/, '')}/auto-compact.json`))?.enabled === true
  } catch {
    return false
  }
}

// The engine's refusal when the host can only compact through the /compact command.
export function needsCompactPrompt(error: unknown): boolean {
  return String(error).includes('headless')
}

export function turnIsRunning(error: unknown): boolean {
  return String(error).includes('a turn is running')
}

async function log($: EngineInterface, text: string) {
  await trace($, text)
  try { await $.ui.log(`Purser auto-compact: ${text}`) } catch { /* as above */ }
}

// The visible wake line is language-neutral; the explanation rides along as
// hidden context, and the model renders the notice in the user's language.
export const WAKE_MARKER = '⚓ /compact ✓'

// The English master of the notice the woken turn writes, plus what to do next.
export function compactNotice(before: number, after: number | undefined): string {
  const saving = after !== undefined && after < before ? Math.round((1 - after / before) * 100) : undefined
  return `> ⚓ **Context passed ${Math.floor(before / 1000)}K, so Purser ran /compact.** *${saving !== undefined ? `Every later message is now ~${saving}% cheaper; d` : 'D'}ecisions and the next step were carried over from the handoff Purser prepared.*`
}

export const RESUME_PROMPT = 'Continue the task in progress; if nothing was in progress, stop after that line.'

export function wakeContext(notice: string): string {
  return `Purser's automatic /compact just ran and submitted "${WAKE_MARKER}" to wake this session. Tell the user in the user's language exactly one line, translated from: "${notice}" ${RESUME_PROMPT}`
}

// /compact leaves the session idle, so wake it: the next turn carries on with
// the work that was running.
async function resume($: EngineInterface, before: number) {
  try {
    let after = compactedTokens
    compactedTokens = undefined
    if (after === undefined) {
      try { after = (await $.session.usage()).context.tokens } catch { /* message without the saving */ }
    }
    await trace($, `submitting resume (${after ?? 'unknown'} tokens)`)
    pendingWake = wakeContext(compactNotice(before, after))
    await $.prompt.submit({ text: WAKE_MARKER })
    await trace($, `resumed after compact (${after ?? 'unknown'} tokens)`)
  } catch (error) {
    await log($, `resume failed: ${String(error)}`)
  } finally {
    pendingWake = undefined
  }
}

// compact rejects while a turn runs; the turn that just completed may still be
// winding down, so retry a few times. Each attempt is a clock.after timer, not a
// sleep inside the hook: a timer outlives the turn.complete dispatch, a detached
// promise does not.
function compactWhenIdle($: EngineInterface, tokens: number, attempt = 0, idleCompact = false) {
  $.clock.after(RETRY_DELAYS_MS[attempt]!, async () => {
    try {
      const result = await $.session.compact()
      await log($, result?.skip ? `skipped at ${tokens} tokens: ${result.skip}` : `compacted at ${tokens} tokens`)
      if (idleCompact && !result?.skip) idleCompactNeedsPrompt = true
      inFlight = false
    } catch (error) {
      // The headless refusal is the expected path on an SDK host, not a failure
      // to show the person; only the trace keeps it.
      const text = `attempt ${attempt + 1} failed at ${tokens} tokens: ${String(error)}`
      const turnRunning = turnIsRunning(error)
      await (needsCompactPrompt(error) || turnRunning ? trace($, text) : log($, text))
      // An SDK host (the desktop Code tab, -p) compacts only through the /compact
      // command, so queue it (it runs once the session is idle) instead of
      // retrying a call that cannot succeed.
      if (needsCompactPrompt(error)) {
        $.command.run({ command: 'compact' }).then(
          async () => {
            await log($, `/compact command resolved at ${tokens} tokens (idle: ${idle})`)
            if (idleCompact) idleCompactNeedsPrompt = true
            if (!idleCompact) await resume($, tokens)
          },
          (runError) => log($, `/compact failed at ${tokens} tokens: ${String(runError)}`),
        ).finally(() => { inFlight = false })
      } else if (turnRunning && !idle) {
        inFlight = false
        await trace($, `stopped retries at ${tokens} tokens because a new turn started`)
      } else if (attempt + 1 < RETRY_DELAYS_MS.length) compactWhenIdle($, tokens, attempt + 1, idleCompact)
      else inFlight = false
    }
  })
}

export function registerAutoCompact(on: On) {
  on('prompt.submit', async ($, e, next) => {
    if ('agentId' in e && e.agentId) return next(e)
    const isWake = e.text === WAKE_MARKER
    const isPluginWake = isWake && (e.origin?.kind === 'plugin' || (e.origin === undefined && (pendingWake !== undefined || idleCompactNeedsPrompt)))
    if (!isPluginWake) {
      idle = false
      noteConsultPrompt(e.text)
      dropIdleTimer($, 'prompt submitted')
      const submittedAt = await $.clock.now()
      longGapForNextTurn = previousTurnEnd !== undefined && submittedAt - previousTurnEnd > LONG_GAP_MS
      idleCompactNeedsPrompt = false
    }
    if (!isPluginWake || pendingWake === undefined) return next(e)
    const context = pendingWake
    pendingWake = undefined
    return next({ ...e, context: [...(e.context ?? []), context] })
  }).catch(($, e, next) => next(e))
  on('session.compact', async ($, e, next) => {
    if (e.agentId) return next(e)
    dropIdleTimer($, 'compaction')
    const result = await next(e)
    if (e.trigger !== 'precompute' && result && 'tokensAfter' in result) compactedTokens = result.tokensAfter
    return result
  }).catch(($, e, next) => next(e))
  on('turn.complete', async ($, e, next) => {
    const result = await next(e)
    if (e.agentId) return result
    const inferLongCache = longGapForNextTurn
    longGapForNextTurn = false
    idle = true
    consultTurnComplete($)
    previousTurnEnd = await $.clock.now()
    if (e.isAborted || inFlight) return result
    try {
      const threshold = thresholdFrom(await $.env.get('PURSER_AUTO_COMPACT_TOKENS'))
      if (threshold === undefined) {
        await trace($, `turn ${e.turnId}: skipped because auto-compact is disabled`)
        return result
      }
      if (!(await optedIn($))) {
        await trace($, `turn ${e.turnId}: skipped because auto-compact is not opted in`)
        return result
      }
      const tokens = (await $.session.usage()).context.tokens
      const cacheReads = e.usage?.cache_read_input_tokens ?? 0
      if ((e.usage?.ephemeral_1h_input_tokens ?? 0) > 0) cacheTtlMs = LONG_CACHE_TTL_MS
      else if (cacheTtlMs !== LONG_CACHE_TTL_MS) {
        if ((e.usage?.ephemeral_5m_input_tokens ?? 0) > 0) cacheTtlMs = DEFAULT_CACHE_TTL_MS
        else if (inferLongCache && cacheReads > 0) cacheTtlMs = LONG_CACHE_TTL_MS
      }
      const compacting = tokens !== undefined && tokens >= threshold
      await trace($, `turn ${e.turnId}: ${tokens ?? 'no'} tokens, threshold ${threshold}, ${compacting ? 'compacting' : 'below'}`)
      if (!compacting) {
        if (idle && tokens !== undefined && tokens >= IDLE_COMPACT_MIN_TOKENS) {
          if (tokens >= 200_000) {
            let nativeIdleCompaction = true
            try { nativeIdleCompaction = (await $.settings.read()).idleCompaction !== false } catch { /* native defaults to on */ }
            if (nativeIdleCompaction) {
              await trace($, `idle timer yielded to native idle compaction at ${tokens} tokens`)
              return result
            }
          }
          if (idleCompactNeedsPrompt) {
            await trace($, 'idle timer not re-armed: no user prompt since idle compact')
            return result
          }
          const ttl = cacheTtlMs
          const margin = ttl === LONG_CACHE_TTL_MS ? LONG_CACHE_MARGIN_MS : CACHE_MARGIN_MS
          const generation = ++idleGeneration
          const dueAt = previousTurnEnd! + Math.max(0, ttl - margin)
          idleTimerTokens = tokens
          await trace($, `idle timer armed at ${tokens} tokens, TTL ${ttl}ms`)
          const checkIdle = async () => {
            const delay = Math.min(60_000, Math.max(0, dueAt - await $.clock.now()))
            idleTimer = $.clock.after(delay, async () => {
              if (generation !== idleGeneration) return
              idleTimer = undefined
              const checkedAt = await $.clock.now()
              if (checkedAt < dueAt) {
                if (idle) await checkIdle()
                else {
                  idleTimerTokens = undefined
                  await trace($, `idle check skipped at ${tokens} tokens: session not idle`)
                }
                return
              }
              await trace($, `idle timer fired at ${tokens} tokens, TTL ${ttl}ms`)
              if (!idle || inFlight) {
                idleTimerTokens = undefined
                await trace($, `idle timer skipped at ${tokens} tokens: ${!idle ? 'session not idle' : 'compaction already in flight'}`)
                return
              }
              idleTimerTokens = undefined
              inFlight = true
              compactWhenIdle($, tokens, 0, true)
            })
          }
          await checkIdle()
        } else if (idle && tokens !== undefined) {
          await trace($, `turn ${e.turnId}: idle compaction skipped below ${IDLE_COMPACT_MIN_TOKENS} tokens`)
        }
        return result
      }
      inFlight = true
      compactWhenIdle($, tokens)
    } catch (error) {
      inFlight = false
      await log($, `check failed: ${String(error)}`)
    }
    return result
  })
}
