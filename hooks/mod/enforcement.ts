import type { EngineInterface, On } from 'claude-code'
import { noteConsultSkill } from './consultwake.js'
type PostEvent = 'PostToolUse' | 'PostToolUseFailure'
const editTools = new Set(['Edit', 'Write', 'MultiEdit', 'NotebookEdit'])
const shellEditTools = new Set(['Bash', 'PowerShell'])
const editReported = new Set<string>()

function shellWriteShape(command: unknown): boolean {
  if (typeof command !== 'string') return false
  const text = command.replace(/2\s*>(?!&)|\d+\s*>&|>&/g, ' ')
  return /(?:\b(?:sed|perl)\b[^\n]*(?:--in-place|(?:^|\s)-\S*i\S*)|\b(?:python3?|py|node)\b[^\n]*(?:\s-[ce]\b|<<)|\b(?:tee|Set-Content|Add-Content|Out-File)\b|\[\s*(?:System\.)?IO\.File\s*\]\s*::|(?:^|[^0-9&])(?:>>?|1>>?)\s*[^\s])/i.test(text)
}
const postToolUseFailureTools = new Set([
  'mcp__codex-main__codex', 'mcp__codex-main__codex-reply',
  'mcp__codex-main__codex_start', 'mcp__codex-main__codex_result',
  'mcp__codex-main__codex_cancel',
  'mcp__plugin_purser_codex-main__codex', 'mcp__plugin_purser_codex-main__codex-reply',
  'mcp__plugin_purser_codex-main__codex_start', 'mcp__plugin_purser_codex-main__codex_result',
  'mcp__plugin_purser_codex-main__codex_cancel',
])
const postToolUseTools = new Set([
  'mcp__codex-main__codex', 'mcp__codex-main__codex-reply',
  'mcp__codex-main__codex_start', 'mcp__codex-main__codex_result',
  'mcp__codex-main__codex_cancel', 'mcp__codex-main__codex_apply',
  'mcp__plugin_purser_codex-main__codex', 'mcp__plugin_purser_codex-main__codex-reply',
  'mcp__plugin_purser_codex-main__codex_start', 'mcp__plugin_purser_codex-main__codex_result',
  'mcp__plugin_purser_codex-main__codex_cancel', 'mcp__plugin_purser_codex-main__codex_apply',
])

// The Go PreToolUse request. A subagent's call carries agent_id, so Go can gate
// its codex_apply on main Claude's recorded acceptance.
export function preRequest(e: Record<string, unknown>, sessionId: string, cwd: string) {
  const { tool, tool_use_id, agentId, ...tool_input } = e
  return {
    session_id: sessionId, cwd, hook_event_name: 'PreToolUse',
    tool_name: tool, tool_use_id, tool_input,
    agent_id: typeof agentId === 'string' ? agentId : '',
  }
}

function mapPostToolUse(event: PostEvent, stdout: string): {
  updatedToolOutput?: unknown
  additionalContext?: string[]
  systemMessage?: string
} {
  if (!stdout.trim()) return {}
  const output = JSON.parse(stdout)
  if (output !== null && typeof output === 'object' && !Array.isArray(output) && Object.keys(output).length === 0) return {}
  const specific = output?.hookSpecificOutput
  if (specific?.hookEventName !== event) throw new Error(`invalid Go ${event} output`)
  if (specific.updatedToolOutput !== undefined && !Array.isArray(specific.updatedToolOutput)) {
    throw new Error(`invalid Go ${event} updatedToolOutput`)
  }
  if (specific.additionalContext !== undefined && typeof specific.additionalContext !== 'string') {
    throw new Error(`invalid Go ${event} additionalContext`)
  }
  if (output.systemMessage !== undefined && typeof output.systemMessage !== 'string') {
    throw new Error(`invalid Go ${event} systemMessage`)
  }
  return {
    ...(specific.updatedToolOutput !== undefined ? { updatedToolOutput: specific.updatedToolOutput } : {}),
    ...(specific.additionalContext ? { additionalContext: [specific.additionalContext] } : {}),
    ...(output.systemMessage ? { systemMessage: output.systemMessage } : {}),
  }
}

const binaryPaths = new Map<string, Promise<string>>()

async function goBinary($: EngineInterface): Promise<string> {
  const root = $.plugin.root
  let binary = binaryPaths.get(root)
  if (!binary) {
    binary = detectBinary($).catch(error => { binaryPaths.delete(root); throw error })
    binaryPaths.set(root, binary)
  }
  return binary
}

async function detectBinary($: EngineInterface): Promise<string> {
  const os = await $.env.get('OS')
  const ostype = await $.env.get('OSTYPE')
  const architecture = await $.env.get('PROCESSOR_ARCHITECTURE')
  const hosttype = await $.env.get('HOSTTYPE')
  let goos = os === 'Windows_NT' ? 'windows' :
    /darwin/i.test(ostype ?? '') ? 'darwin' : /linux/i.test(ostype ?? '') ? 'linux' : ''
  let goarch = /^(amd64|x86_64)$/i.test(architecture ?? hosttype ?? '') ? 'amd64' :
    /^(arm64|aarch64)$/i.test(architecture ?? hosttype ?? '') ? 'arm64' : ''
  if (!goos || !goarch) {
    const uname = await $.process.run(['uname', '-s', '-m'], { timeoutMs: 1000 })
    if (uname.exitCode !== 0) throw new Error('platform detection failed')
    const [system, machine] = uname.stdout.trim().split(/\s+/)
    goos ||= /darwin/i.test(system ?? '') ? 'darwin' : /linux/i.test(system ?? '') ? 'linux' : ''
    goarch ||= /^(amd64|x86_64)$/i.test(machine ?? '') ? 'amd64' :
      /^(arm64|aarch64)$/i.test(machine ?? '') ? 'arm64' : ''
  }
  const osName = goos.toLowerCase()
  const archName = goarch.toLowerCase()
  if (!['windows/amd64', 'windows/arm64', 'linux/amd64', 'linux/arm64', 'darwin/amd64', 'darwin/arm64'].includes(`${osName}/${archName}`)) {
    throw new Error(`unsupported platform: ${goos}/${goarch}`)
  }
  return `${$.plugin.root}/bin/purser-hook-${osName}-${archName}${osName === 'windows' ? '.exe' : ''}`
}

async function handlePostToolUse<E extends { tool_name: string; cwd: string; hookSpecificOutput?: { hookEventName?: string }; tool_response?: unknown }, R extends { additionalContext?: readonly string[] }>(
  event: PostEvent, $: EngineInterface, e: E, next: (e: E) => R | Promise<R>,
) {
  const prior = await next(e)
  const skillInput = (e as E & { tool_input?: { skill?: unknown } }).tool_input
  const consultSkill = event === 'PostToolUse' && e.tool_name === 'Skill' && skillInput?.skill === 'purser:consult'
  if (consultSkill) {
    if ((e as E & { agent_id?: unknown }).agent_id || await $.env.get('PURSER_WORKER') === '1') return prior
    try {
      const binary = await goBinary($)
      const result = await $.process.run([binary, 'enforce'], { cwd: e.cwd, stdin: JSON.stringify(e), timeoutMs: 300000 })
      if (result.exitCode !== 0) throw new Error(`helper exited with code ${result.exitCode}`)
      const mapped = mapPostToolUse(event, result.stdout)
      if (mapped.additionalContext?.some(text => text.startsWith('Consult started ('))) noteConsultSkill()
      return mapped.additionalContext ? { ...prior, additionalContext: [...(prior.additionalContext ?? []), ...mapped.additionalContext] } : prior
    } catch (error) {
      const detail = error instanceof Error ? `${error.name} ${error.message}` : String(error)
      const reason = /timeout|timed out/i.test(detail) ? 'timed out; start may be unconfirmed' : 'could not run or confirm start'
      return { ...prior, additionalContext: [...(prior.additionalContext ?? []), `Consult could not start: helper ${reason}.`] }
    }
  }
  if (event === 'PostToolUse' && !postToolUseTools.has(e.tool_name)) return prior
  if (event === 'PostToolUseFailure' && !postToolUseFailureTools.has(e.tool_name)) return prior
  if (e.hookSpecificOutput?.hookEventName === event ||
      (e.tool_response as { hookSpecificOutput?: { hookEventName?: string } } | undefined)?.hookSpecificOutput?.hookEventName === event) return prior
  let failureReason = 'helper could not run'
  try {
    const binary = await goBinary($)
    const result = await $.process.run([binary, 'enforce'], {
      cwd: e.cwd,
      stdin: JSON.stringify(e),
      timeoutMs: 300000,
    })
    if (result.exitCode !== 0) {
      failureReason = `helper exited with code ${result.exitCode}`
      throw new Error(failureReason)
    }
    let mapped: ReturnType<typeof mapPostToolUse>
    try {
      mapped = mapPostToolUse(event, result.stdout)
    } catch {
      failureReason = 'invalid helper output'
      throw new Error(failureReason)
    }
    if (mapped.systemMessage) {
      try { await $.ui.toast(mapped.systemMessage) }
      catch { /* Toast delivery must not discard a valid enforcement result. */ }
    }
    if (!mapped.updatedToolOutput && !mapped.additionalContext && !mapped.systemMessage) return prior
    return {
      ...prior,
      ...(mapped.updatedToolOutput ? { updatedToolOutput: mapped.updatedToolOutput } : {}),
      ...(mapped.additionalContext ? { additionalContext: [...(prior.additionalContext ?? []), ...mapped.additionalContext] } : {}),
    }
  } catch {
    return {
      ...prior,
      additionalContext: [...(prior.additionalContext ?? []),
        `Purser ${event} enforcement failed for this tool call (${e.tool_name ?? 'unknown tool'}): ${failureReason}. FULL Claude review is required.`],
    }
  }
}

export function register(on: On) {
  on("classic.PostToolUse", ($, e, next) => handlePostToolUse('PostToolUse', $, e, next)).catch(($, e, next) => next(e))
  on("classic.PostToolUseFailure", ($, e, next) => handlePostToolUse('PostToolUseFailure', $, e, next)).catch(($, e, next) => next(e))

  on('classic.PreToolUse', async ($, e, next) => {
    const guardedEdit = editTools.has(e.tool) || shellEditTools.has(e.tool) && shellWriteShape((e as Record<string, unknown>).command)
    if (guardedEdit) {
      let sessionId = ''
      try {
        if ((e as Record<string, unknown>).agentId) return next(e)
        if (await $.env.get('PURSER_WORKER') === '1') return next(e)
        const [id, cwd] = await Promise.all([$.session.id(), $.session.cwd()])
        sessionId = id
        const result = await $.process.run([await goBinary($)], {
          cwd, stdin: JSON.stringify(preRequest(e, sessionId, cwd)), timeoutMs: 2500,
        })
        if (result.exitCode !== 0) throw new Error('Go edit delegation failed')
        const output = result.stdout.trim() ? JSON.parse(result.stdout) : {}
        const specific = output?.hookSpecificOutput
        if (specific?.hookEventName === 'PreToolUse' && specific.permissionDecision === 'deny' &&
            typeof specific.permissionDecisionReason === 'string' && specific.permissionDecisionReason) {
          return { deny: specific.permissionDecisionReason }
        }
        if (Object.keys(output).length) throw new Error('invalid edit delegation output')
      } catch {
        const key = sessionId || '<unknown>'
        if (!editReported.has(key)) {
          editReported.add(key)
          try { await $.ui.log('Go edit delegation failed; edit continued unchanged.') }
          catch { /* logging must not affect edits */ }
        }
      }
      return next(e)
    }
    if (e.tool === 'mcp__plugin_purser_codex-main__codex_wait' || e.tool === 'mcp__codex-main__codex_wait') {
      try {
        const [sessionId, cwd] = await Promise.all([$.session.id(), $.session.cwd()])
        const result = await $.process.run([await goBinary($)], {
          cwd, stdin: JSON.stringify(preRequest(e, sessionId, cwd)), timeoutMs: 2500,
        })
        if (result.exitCode !== 0) return next(e)
        const specific = JSON.parse(result.stdout)?.hookSpecificOutput
        if (!specific || specific.hookEventName !== 'PreToolUse' || specific.permissionDecision !== 'allow') return next(e)
        return { allow: true }
      } catch {
        return next(e)
      }
    }
    if (!postToolUseTools.has(e.tool) && !postToolUseFailureTools.has(e.tool)) return next(e)
    try {
      const binary = await goBinary($)
      const sessionId = await $.session.id()
      const cwd = await $.session.cwd()
      const result = await $.process.run([binary, 'mcp-handoff'], {
        cwd,
        stdin: JSON.stringify(preRequest(e, sessionId, cwd)),
        timeoutMs: 10000,
      })
      if (result.exitCode !== 0) return { deny: `MCP handoff publication failed: ${result.stderr || `exit ${result.exitCode}`}` }
      return next(e)
    } catch (error) {
      return { deny: `MCP handoff publication failed: ${error instanceof Error ? error.message : String(error)}` }
    }
  }).catch(($, e, next) => {
    if (postToolUseTools.has(e.tool) || postToolUseFailureTools.has(e.tool)) {
      return { deny: 'MCP handoff publication failed; Purser hook rejected.' }
    }
    return next(e)
  })
}
