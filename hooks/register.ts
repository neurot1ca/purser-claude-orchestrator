import type { EngineInterface, On, ResultOf } from 'claude-code'
import { buildReadEvent, platformBinary } from './mod/read.js'
import { mapHookOutput } from './mod/lifecycle.js'
import type { LifecycleEvent } from './mod/lifecycle.js'
import { registerBoard } from './mod/board.js'
import { registerUsage } from './mod/usage.js'
import { register as registerEnforcement } from './mod/enforcement.js'
import { registerClaudeWork } from './mod/claude-work.js'
import { registerAutoCompact } from './mod/autocompact.js'
import { scheduleConsultWake } from './mod/consultwake.js'
import { registerLanguage } from './mod/language.js'
import { cancelClaudeWake, registerClaudeWake, registerQuotaWake } from './mod/quotawake.js'

const reported = new Set<string>()
const lifecycleReported = new Set<string>()
let binaryPath: Promise<string> | undefined
let readyBinary: string | undefined

async function detectBinary($: EngineInterface): Promise<string> {
  const os = await $.env.get('OS')
  const ostype = await $.env.get('OSTYPE')
  const arch = await $.env.get('PROCESSOR_ARCHITECTURE')
  const hosttype = await $.env.get('HOSTTYPE')
  let goos = os === 'Windows_NT' ? 'windows' :
    /darwin/i.test(ostype ?? '') ? 'darwin' : /linux/i.test(ostype ?? '') ? 'linux' : ''
  let goarch = /^(amd64|x86_64)$/i.test(arch ?? hosttype ?? '') ? 'amd64' :
    /^(arm64|aarch64)$/i.test(arch ?? hosttype ?? '') ? 'arm64' : ''
  if (!goos || !goarch) {
    const uname = await $.process.run(['uname', '-s', '-m'], { timeoutMs: 1000 })
    if (uname.exitCode !== 0) throw new Error('platform detection failed')
    const [system, machine] = uname.stdout.trim().split(/\s+/)
    goos ||= /darwin/i.test(system ?? '') ? 'darwin' : /linux/i.test(system ?? '') ? 'linux' : ''
    goarch ||= /^(amd64|x86_64)$/i.test(machine ?? '') ? 'amd64' :
      /^(arm64|aarch64)$/i.test(machine ?? '') ? 'arm64' : ''
  }
  return `${$.plugin.root}/bin/${platformBinary(goos, goarch)}`
}

async function lifecycle(
  $: EngineInterface,
  e: { session_id: string; cwd: string; transcript_path?: string; transcript_records?: unknown[] },
  next: (e: unknown) => ResultOf['classic.Stop'] | Promise<ResultOf['classic.Stop']>,
  name: LifecycleEvent,
) {
  if (name === 'UserPromptSubmit') cancelClaudeWake()
  const prior = await next(e)
  if (name === 'UserPromptSubmit' || name === 'Stop') $.ui.invalidate('ui.render')
  let mapped: ReturnType<typeof mapHookOutput> = {}
  try {
    if (name === 'PreCompact' && !e.transcript_path) {
      // Diskless hosts leave transcript_path empty; read their live conversation.
      try {
        const [messages, usage] = await Promise.all([$.session.messages({ as: 'api' }), $.session.usage()])
        e = { ...e, transcript_records: messages.map(message => ({
          type: message.role,
          message: { ...message, ...(message.role === 'assistant' ? { usage: { input_tokens: usage.context.tokens } } : {}) },
        })) }
      } catch { /* Keep the existing lifecycle path if the session cannot be read. */ }
    }
    binaryPath ??= detectBinary($).catch(error => {
      binaryPath = undefined
      throw error
    })
    readyBinary = await binaryPath
    const result = await $.process.run([readyBinary], {
      cwd: e.cwd,
      stdin: JSON.stringify(e),
      timeoutMs: 60000,
    })
    if (result.exitCode !== 0) throw new Error(`Go ${name} helper exited ${result.exitCode}`)
    if ((result.stderr ?? '').includes('Claude work observation failed')) {
      const key = e.session_id || '<unknown>'
      if (!lifecycleReported.has(key)) {
        lifecycleReported.add(key)
        try { await $.ui.log('Claude work observation failed; hook decision continued unchanged.') }
        catch { /* Observation logging must not affect hooks. */ }
      }
    }
    mapped = mapHookOutput(name, result.stdout)
    if (mapped.systemMessage) {
      try { await $.ui.toast(mapped.systemMessage) }
      catch { /* Toast delivery must not discard the mapped lifecycle result. */ }
    }
  } catch {
    const key = e.session_id || '<unknown>'
    if (!lifecycleReported.has(key)) {
      lifecycleReported.add(key)
      try { await $.ui.log('Go context lifecycle failed; event continued unchanged.') }
      catch { /* logging must not affect hooks */ }
    }
  }
  if (prior.block || (!mapped.block && !mapped.additionalContext)) return prior
  if (mapped.block) return { ...prior, block: mapped.block }
  return { ...prior, additionalContext: [...(prior.additionalContext ?? []), ...mapped.additionalContext!] }
}

export function register(on: On) {
  registerClaudeWork(on)
  registerUsage(on)
  registerBoard(on)
  registerEnforcement(on)
  registerAutoCompact(on)
  registerLanguage(on)
  registerQuotaWake(on)
  registerClaudeWake(on)

  on('tool.call', { tool: 'Read' }, async ($, e, next) => {
    // Read telemetry must stay within the handler's host lifetime.
    const binary = readyBinary
    if (!binary) return next(e)
    let sessionId = ''
    try {
      const [currentSession, cwd] = await Promise.all([$.session.id(), $.session.cwd()])
      sessionId = currentSession
      const event = buildReadEvent(e, sessionId, cwd)
      const result = await $.process.run([binary], {
        cwd,
        stdin: JSON.stringify(event),
        timeoutMs: 5000,
      })
      if (result.exitCode !== 0) throw new Error(`Go Read helper exited ${result.exitCode}`)
    } catch {
      const key = sessionId || '<unknown>'
      if (!reported.has(key)) {
        reported.add(key)
        try { await $.ui.log('Go Read telemetry failed; Read continued unchanged.') }
        catch { /* telemetry must not affect Read */ }
      }
    }
    return next(e)
  }).catch(($, e, next) => next(e))

  on('classic.UserPromptSubmit', async ($, e, next) => {
    const prior = await next(e)
    return lifecycle($, e, () => prior, 'UserPromptSubmit').catch(() => prior)
  }).catch(($, e, next) => next(e))
  on('classic.SessionStart', async ($, e, next) => {
    const prior = await next(e)
    if (!('agent_id' in e && e.agent_id) && e.source !== 'compact') scheduleConsultWake($)
    return lifecycle($, e, () => prior, 'SessionStart').catch(() => prior)
  }).catch(($, e, next) => next(e))
  on('classic.PreCompact', async ($, e, next) => {
    const prior = await next(e)
    return lifecycle($, e, () => prior, 'PreCompact').catch(() => prior)
  }).catch(($, e, next) => next(e))
  on('classic.Stop', async ($, e, next) => {
    const prior = await next(e)
    return lifecycle($, e, () => prior, 'Stop').catch(() => prior)
  }).catch(($, e, next) => next(e))
}
