import type { EngineInterface, On } from 'claude-code'
import { stateRoot } from './state-root.js'
import { projectKeyForCwd } from './project-key.js'

type Job = Record<string, any>

export type BoardFiles = {
  indexes: Job[]
  jobs: Job[]
  claude?: Job[]
  leases?: Job
  bundles?: Record<string, Job>
}

type SummaryPart = { text: string; color?: string; dimColor?: boolean }
type JobBoard = { summary: SummaryPart[]; detail: string }

const routeMinutes: Record<string, number> = {
  mechanical: 3, subtle: 5, normal: 5, consequential: 8,
  escalated: 12, operation: 3, plan_standard: 8,
}

const clean = (value: unknown) => String(value ?? '—').replace(/\|/g, '\\|').replace(/[\r\n]/g, ' ')
const safeClaudeText = (value: unknown) => String(value ?? 'unknown').replace(/[\x00-\x1f\x7f]/g, ' ').replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;').replace(/[\\`*_{}\[\]()#+!~|]/g, '\\$&')
const finiteTime = (value: unknown): value is number => typeof value === 'number' && Number.isFinite(value)
const duration = (seconds: number) => {
  const whole = Math.floor(Math.max(0, seconds))
  const minutes = Math.floor(whole / 60)
  const remainder = whole % 60
  if (!minutes) return `${remainder}s`
  return remainder ? `${minutes}m ${remainder}s` : `${minutes}m`
}

export function renderJobBoard(files: BoardFiles, now = Date.now() / 1000, windows = false): JobBoard | undefined {
  const jobsById = new Map(files.jobs.filter(job => typeof job.jobId === 'string').map(job => [job.jobId, job]))
  const indexed = files.indexes.flatMap(index => {
    const jobId = index.jobId
    const job = typeof jobId === 'string' ? jobsById.get(jobId) : undefined
    return job && job.jobId === jobId && job.call === index.call ? [{ job, index }] : []
  })
  const labels = new Map(indexed.filter(({ job }) => typeof job.label === 'string').map(({ job }) => [job.jobId, job.label]))
  const queuedBehind = new Map<string, string>()
  const owners = files.leases?.owners
  if (owners && typeof owners === 'object') {
    const entries = Object.values(owners) as Job[]
    for (const queued of entries) {
      if (queued?.state !== 'QUEUED' || typeof queued.job_id !== 'string') continue
      for (const active of entries) {
        const overlap = Array.isArray(queued.scope) && Array.isArray(active?.scope) &&
          queued.scope.some((left: unknown) => active.scope.some((right: unknown) => {
            if (typeof left !== 'string' || typeof right !== 'string') return false
            const [a, b] = windows ? [left.toLowerCase(), right.toLowerCase()] : [left, right]
            return a === b || a.startsWith(b + '/') || b.startsWith(a + '/')
          }))
        if (active?.state === 'ACTIVE' && overlap && labels.has(active.job_id)) {
          queuedBehind.set(queued.job_id, labels.get(active.job_id)!)
          break
        }
      }
    }
  }

  const latest = new Map<string, { job: Job; index: Job }>()
  for (const item of indexed) {
    const key = typeof item.job.threadId === 'string' && item.job.threadId ? item.job.threadId : item.job.jobId
    const old = latest.get(key)
    if (!old || (Number(item.job.acceptedAt) || 0) > (Number(old.job.acceptedAt) || 0) ||
        (item.job.acceptedAt === old.job.acceptedAt && item.job.jobId > old.job.jobId)) latest.set(key, item)
  }

  const visible = [...latest.values()].filter(({ job }) => {
    if (typeof job.label !== 'string' || !job.label.trim()) return false
    if (job.state === 'QUEUED' || job.state === 'RUNNING') return true
    if (!Number.isInteger(job.boardDisplayCount) || job.boardDisplayCount >= 2) return false
    const finished = finiteTime(job.finishedAt) ? job.finishedAt : job.applyState === 'applied' ? job.appliedAt : undefined
    return !finiteTime(finished) || now - finished < 3600
  })
  const active = visible.filter(({ job }) => job.state === 'QUEUED' || job.state === 'RUNNING')
  const finished = visible.filter(({ job }) => job.state !== 'QUEUED' && job.state !== 'RUNNING')
  const allClaude = (files.claude ?? []).filter(record => record.kind === 'subagent' &&
    (typeof record.agent_type === 'string' && record.agent_type.length > 0 ||
      typeof record.model === 'string' && record.model.length > 0 ||
      ['input_tokens', 'output_tokens', 'cache_read_input_tokens', 'cache_creation_input_tokens'].some(name =>
        Number.isSafeInteger(record.usage?.[name]) && record.usage[name] >= 0)) &&
    (record.state === 'running' || (() => {
      // Dispatchers follow their task's existing display-count, age and retry rules.
      if (record.agent_type === 'purser:dispatcher') {
        return typeof record.task_label === 'string' && visible.some(({ job }) =>
          job.label === record.task_label || job.taskId === record.task_label)
      }
      const finished = [record.finished_at, record.ended_at, record.finishedAt, record.endedAt, record.observed_at]
        .find(value => typeof value === 'string' && Number.isFinite(Date.parse(value)))
      return finished !== undefined && now - Date.parse(finished) / 1000 <= 3600
    })()))
    .sort((a, b) => Number(b.state === 'running') - Number(a.state === 'running') || Date.parse(b.observed_at) - Date.parse(a.observed_at))
  const runningClaude = allClaude.filter(record => record.state === 'running').length
  const claude = allClaude.slice(0, 100)
  if (!active.length && !finished.some(({ job }) => job.boardDisplayCount === 0) && !runningClaude) return undefined

  const applyOf = (job: Job, bundle: Job) => {
    const paths = Array.isArray(job.changed_paths) ? job.changed_paths : bundle.changed_paths
    const threadApplyCoversDelta = typeof job.threadId === 'string' && Array.isArray(paths) && paths.length > 0 &&
      paths.every((path: unknown) => typeof path === 'string') &&
      indexed.some(({ job: other }) => other.threadId === job.threadId && other.applyState === 'applied' &&
        other.applyResult?.applied === true && Array.isArray(other.applyResult.paths) &&
        other.applyResult.paths.every((path: unknown) => typeof path === 'string') &&
        paths.every((path: string) => other.applyResult.paths.includes(path)))
    let apply = job.applyState === 'applied' || threadApplyCoversDelta ? 'applied' :
      job.applyState === 'conflict' ? 'conflict' : '—'
    if (apply === '—' && (['operation', 'plan'].includes(job.phase ?? bundle.phase) || (Object.keys(bundle).length && bundle.apply !== 'codex_apply'))) apply = 'n/a'
    if (apply === '—' && !['QUEUED', 'RUNNING', 'UNKNOWN_OR_IN_PROGRESS'].includes(job.state) && Array.isArray(paths) && paths.length === 0) apply = 'no change'
    return apply
  }
  // A succeeded job is only done once Claude has taken its result and applied
  // (or had nothing to apply); before that it is still moving through review.
  const stageOf = (job: Job, bundle: Job, apply: string) => {
    if (job.state !== 'SUCCEEDED') return undefined
    // Rejected or superseded results are finished decisions, not pending review.
    if (job.applyState === 'rejected' || job.applyState === 'superseded') return 'done'
    if (!Object.keys(bundle).length) return apply === 'applied' ? 'done' : 'fetching'
    if (['applied', 'n/a', 'no change'].includes(apply)) return 'done'
    return job.acceptance ? 'accepted' : 'review'
  }
  const counts = { coding: 0, running: 0, queued: 0, fetching: 0, review: 0, accepted: 0, done: 0, failed: 0, cancelled: 0 }
  let nearestEta: number | undefined
  let quietSeconds = 0
  for (const { job, index } of visible) {
    if (index.route === 'consult') {
      if (job.state === 'SUCCEEDED' && index.stage !== 'FAILED' && index.terminal_failure !== true) counts.done++
      else if (['FAILED', 'TIMED_OUT', 'CANCELLED'].includes(job.state) || index.stage === 'FAILED' || index.terminal_failure === true) counts.failed++
      else counts.running++
    } else if (job.state === 'RUNNING' || job.state === 'UNKNOWN_OR_IN_PROGRESS') {
      counts.coding++
      const started = finiteTime(job.startedAt) ? job.startedAt : job.acceptedAt
      const expected = Number.isInteger(job.etaMinutes) ? job.etaMinutes : routeMinutes[job.route]
      if (finiteTime(started) && Number.isInteger(expected)) {
        const elapsed = Math.max(0, now - started)
        if (elapsed <= expected * 60) nearestEta = Math.min(nearestEta ?? Infinity, expected * 60 - elapsed)
      }
      const lastActivity = [job.liveness?.lastActivityAt, job.lastActivityAt, job.liveness?.checkpointAt, job.checkpointAt]
        .find(finiteTime)
      if (finiteTime(lastActivity)) quietSeconds = Math.max(quietSeconds, now - lastActivity)
    } else if (job.state === 'QUEUED') counts.queued++
    else if (job.state === 'SUCCEEDED') {
      const bundle = files.bundles?.[index.call_key] ?? {}
      counts[stageOf(job, bundle, applyOf(job, bundle))!]++
    }
    else if (job.state === 'CANCELLED') counts.cancelled++
    else counts.failed++
  }
  const summary: SummaryPart[] = [{ text: '⚓', color: 'cyan' }]
  let firstCount = true
  const addCount = (count: number, glyph: string, label: string, color: string) => {
    if (!count) return
    summary.push({ text: firstCount ? ' ' : ' · ', dimColor: true }, { text: `${glyph} ${count}`, color }, { text: ` ${label}`, dimColor: true })
    firstCount = false
  }
  addCount(counts.coding, '●', 'coding', 'cyan')
  addCount(counts.running, '●', 'running', 'cyan')
  addCount(counts.queued, '◌', 'queued', 'yellow')
  addCount(counts.fetching, '◐', 'fetching result', 'cyan')
  addCount(counts.review, '◑', 'in review', 'magenta')
  addCount(counts.accepted, '◕', 'accepted', 'green')
  addCount(counts.done, '✓', 'done', 'green')
  addCount(counts.failed, '!', 'failed', 'red')
  addCount(counts.cancelled, '−', 'cancelled', 'gray')
  if (nearestEta !== undefined) summary.push({ text: ' · ', dimColor: true }, { text: `next ${duration(nearestEta)}`, dimColor: true })
  if (quietSeconds >= 300) summary.push({ text: ' · ', dimColor: true }, { text: `quiet ${duration(quietSeconds)}`, dimColor: true })
  if (runningClaude) summary.push({ text: ' · ', dimColor: true }, { text: `Claude subagents running ${runningClaude}`, dimColor: true })

  const rows = visible.map(({ job, index }) => {
    const raw = job.state
    const consult = index.route === 'consult'
    const bundle = files.bundles?.[index.call_key] ?? {}
    const apply = applyOf(job, bundle)
    let state = consult
      ? raw === 'SUCCEEDED' && index.stage !== 'FAILED' && index.terminal_failure !== true ? 'done'
        : ['FAILED', 'TIMED_OUT', 'CANCELLED'].includes(raw) || index.stage === 'FAILED' || index.terminal_failure === true ? 'failed' : 'running'
      : ({ QUEUED: 'queued', RUNNING: 'coding', SUCCEEDED: 'done', FAILED: 'failed',
      TIMED_OUT: 'failed', CANCELLED: 'cancelled', UNKNOWN_OR_IN_PROGRESS: 'coding' } as Record<string, string>)[raw] ?? 'failed'
    const stage = consult ? undefined : stageOf(job, bundle, apply)
    if (!consult) state = ({ fetching: 'coded · fetching result', review: 'in review', accepted: 'accepted', done: 'done' } as Record<string, string>)[stage ?? ''] ?? state
    if (!consult && raw === 'QUEUED' && queuedBehind.has(job.jobId)) state = `queued behind ${queuedBehind.get(job.jobId)}`
    if (!consult && raw === 'QUEUED' && job.notBefore && typeof job.quotaResetAt === 'string') {
      state += ` · Codex quota reset ${clean(job.quotaResetAt)}`
    }
    if (!consult && raw === 'RUNNING' && job.errorCode === 'STALLED') state = 'stalled'
    if (!consult && raw === 'RUNNING') {
      const lastActivity = [job.liveness?.lastActivityAt, job.lastActivityAt, job.liveness?.checkpointAt, job.checkpointAt]
        .find(finiteTime)
      if (finiteTime(lastActivity)) {
        const agent = typeof job.activeAgent === 'string' ? ` ${clean(job.activeAgent)}` : ''
        state += ` ·${agent} active ${Math.floor(Math.max(0, now - lastActivity))}s ago`
      }
    }

    let review = consult ? 'skipped' : '—'
    if (!consult && bundle.reviewer1_result) review = bundle.reviewer1_result === 'REVIEWER1_UNAVAILABLE' ? 'failed' : 'reviewed'
    else if (!consult && bundle.reviewer1_skipped_reason) review = bundle.reviewer1_skipped_reason === 'REVIEWER1_UNAVAILABLE' ? 'failed' : 'skipped'
    else if (!consult && ['operation', 'plan'].includes(job.phase ?? bundle.phase)) review = 'skipped'
    else if (!consult && (['FULL', 'AUDIT'].includes(bundle.claude_review_mode) || ['FAILED', 'TIMED_OUT'].includes(raw))) review = 'failed'

    let eta = '—'
    if (!consult && raw === 'QUEUED' && finiteTime(job.acceptedAt)) {
      eta = `waited ${duration(now - job.acceptedAt)}`
    } else if (!consult && raw === 'RUNNING') {
      const started = finiteTime(job.startedAt) ? job.startedAt : job.acceptedAt
      if (finiteTime(started)) {
        const elapsed = Math.max(0, now - started)
        const expected = Number.isInteger(job.etaMinutes) ? job.etaMinutes : routeMinutes[job.route]
        eta = Number.isInteger(expected) && elapsed <= expected * 60
          ? `${duration(elapsed)} elapsed, ${duration(expected * 60 - elapsed)} left`
          : `${duration(elapsed)} elapsed`
      }
    }
    const model = typeof job.model === 'string' && typeof job.effort === 'string'
      ? `${clean(job.model)} (${clean(job.effort)})` : '—'
    const line = `| ${clean(job.label)} | ${model} | ${state} | ${eta} | ${review} | ${consult ? 'n/a' : apply} |`
    const timestamp = raw === 'QUEUED' || raw === 'RUNNING' ? job.acceptedAt :
      job.applyState === 'applied' && finiteTime(job.appliedAt) ? job.appliedAt : job.finishedAt
    // Coding and post-coding stages lead, queued jobs follow, finished jobs last.
    const rank = raw === 'RUNNING' ? 0 : stage && stage !== 'done' ? 1 : raw === 'QUEUED' ? 2 : 3
    return { line, rank, timestamp: finiteTime(timestamp) ? timestamp : 0 }
  }).sort((a, b) => a.rank - b.rank || b.timestamp - a.timestamp)
  const claudeRows = claude.map(record => {
    const state = record.state === 'response_finished' || record.state === 'finished' ? 'done' :
      record.state === 'session_ended' ? 'ended' : typeof record.state === 'string' ? record.state : 'unknown'
    const elapsed = Number.isSafeInteger(record.duration_ms) && record.duration_ms >= 0 ? record.duration_ms / 1000 :
      state === 'running' && typeof record.started_at === 'string' && Number.isFinite(Date.parse(record.started_at)) ? now - Date.parse(record.started_at) / 1000 : undefined
    const task = record.agent_type === 'purser:dispatcher' && typeof record.task_label === 'string' && record.task_label.trim()
      ? ` · ${safeClaudeText(record.task_label)}` : ''
    return `| ${safeClaudeText(record.agent_type)}${task} | ${safeClaudeText(record.model)} | ${state} | ${elapsed === undefined ? 'unknown' : duration(elapsed)} |`
  })
  return {
    summary,
    detail: [
      ...(rows.length ? ['| ⚓ Task | Model | State | ETA | Review | Apply |', '| --- | --- | --- | --- | --- | --- |', ...rows.map(row => row.line)] : []),
      ...(claude.length ? [...(rows.length ? [''] : []), '### Claude subagents', '| Agent type | Model | State | Duration |', '| --- | --- | --- | --- |', ...claudeRows,
        ...(allClaude.length > claude.length ? [`Omitted Claude subagents: ${allClaude.length - claude.length}`] : [])] : []),
    ].join('\n'),
  }
}

let latestJobs: { cwd: string; files: BoardFiles } | undefined

// Usage reuses the board's project-filtered records without another disk read.
export function cachedProjectJobs(cwd: string): BoardFiles | undefined {
  return latestJobs?.cwd === cwd ? latestJobs.files : undefined
}

async function readBoard($: EngineInterface, cwd: string): Promise<JobBoard | undefined> {
  const os = await $.env.get('OS')
  const [purserState, claudeConfig, home] = await Promise.all([
    $.env.get('PURSER_STATE_DIR'),
    $.env.get('CLAUDE_CONFIG_DIR'),
    os === 'Windows_NT' ? $.env.get('USERPROFILE') : $.env.get('HOME'),
  ])
  const runtime = stateRoot({ purserState, claudeConfig, home })
  if (!runtime) throw new Error('home directory unavailable')
  const [key, sessionId] = await Promise.all([projectKeyForCwd($, cwd), $.session.id().catch(() => undefined)])
  const claude = key ? await readClaudeWork($, runtime, key, os === 'Windows_NT') : []
  let entries
  try { entries = await $.fs.list(`${runtime}/async_jobs`) }
  catch (error) {
    const failure = error as { code?: unknown; message?: unknown }
    if (failure?.code === 'ENOENT' ||
        (typeof failure?.message === 'string' && /\b(?:ENOENT|no such file or directory)\b/i.test(failure.message))) {
      latestJobs = { cwd, files: { indexes: [], jobs: [] } }
      return renderJobBoard({ indexes: [], jobs: [], claude }, Date.now() / 1000, os === 'Windows_NT')
    }
    throw error
  }
  const indexes: Job[] = []
  const jobs: Job[] = []
  for (const entry of entries) {
    if (entry.kind !== 'file' || !/^[0-9a-f]{64}\.json$/.test(entry.name)) continue
    try {
      const index = JSON.parse(await $.fs.read(`${runtime}/async_jobs/${entry.name}`))
      if (((!sessionId || index?.session_id !== sessionId) && (!key || index?.project_key !== key)) || typeof index.jobId !== 'string' || !/^[0-9a-f]{64}$/.test(index.jobId)) continue
      const job = JSON.parse(await $.fs.read(`${runtime}/codex_exec_mcp/jobs/${index.jobId}.json`))
      if (job?.jobId !== index.jobId || job.call !== index.call) continue
      indexes.push(index)
      jobs.push(job)
    } catch { /* One missing or malformed record does not hide the other jobs. */ }
  }
  let leases: Job | undefined
  if (key) try { leases = JSON.parse(await $.fs.read(`${runtime}/projects/${key}/scope_leases.json`)) }
  catch { /* Queued jobs remain visible without lease details. */ }
  const bundles: Record<string, Job> = {}
  for (const index of indexes) {
    if (typeof index.call_key !== 'string') continue
    try { bundles[index.call_key] = JSON.parse(await $.fs.read(`${runtime}/bundle_artifacts/${index.call_key}.json`)) }
    catch { /* Review and apply fall back to the job record. */ }
  }
  const files = { indexes, jobs, leases, bundles, claude }
  latestJobs = { cwd, files }
  return renderJobBoard(files, Date.now() / 1000, os === 'Windows_NT')
}

async function readClaudeWork($: EngineInterface, runtime: string, key: string, windows: boolean): Promise<Job[]> {
  try {
    const entries = await $.fs.list(`${runtime}/claude_work`)
    const candidates = entries.filter(entry => entry.kind === 'file' && !entry.isLink && typeof entry.size === 'number' && entry.size <= 8192 &&
      entry.name.startsWith(`${key}-`) && /^[0-9a-f]{16}-[0-9a-f]{64}\.json$/.test(entry.name)).slice(0, 2048)
    // Session rows wait for verified parent linkage; M4 did not establish this capability.
    const found = await Promise.all(candidates.map(async entry => {
      try {
        const raw = await $.fs.read(`${runtime}/claude_work/${entry.name}`)
        if (new TextEncoder().encode(raw).length > 8192) return undefined
        const record = JSON.parse(raw)
        if (record.schema_version !== 1 || record.provider !== 'claude' || record.project_key !== key || record.kind !== 'subagent' ||
            !/^[0-9a-f]{64}$/.test(record.id) || entry.name !== `${key}-${record.id}.json` ||
            typeof record.state !== 'string' || record.state.length > 128 ||
            !['complete', 'partial', 'degraded'].includes(record.metadata_status) ||
            (record.session_id != null && (typeof record.session_id !== 'string' || record.session_id.length > 512)) ||
            (record.agent_id != null && (typeof record.agent_id !== 'string' || record.agent_id.length > 512)) ||
            (record.agent_type != null && (typeof record.agent_type !== 'string' || record.agent_type.length > 512)) ||
            typeof record.observed_at !== 'string' || !Number.isFinite(Date.parse(record.observed_at)) ||
            (record.model != null && (typeof record.model !== 'string' || record.model.length > 512)) ||
            (record.final_excerpt != null && (typeof record.final_excerpt !== 'string' || new TextEncoder().encode(record.final_excerpt).length > 240)) ||
            (record.transcript_path != null && (typeof record.transcript_path !== 'string' || new TextEncoder().encode(record.transcript_path).length > 4096)) ||
            (record.duration_ms != null && (!Number.isSafeInteger(record.duration_ms) || record.duration_ms < 0)) ||
            (record.usage != null && (typeof record.usage !== 'object' || Array.isArray(record.usage) || ['input_tokens', 'output_tokens', 'cache_read_input_tokens', 'cache_creation_input_tokens'].some(name =>
              record.usage[name] != null && (!Number.isSafeInteger(record.usage[name]) || record.usage[name] < 0))))) return undefined
        return record
      } catch { /* Malformed observer records are skipped. */ }
      return undefined
    }))
    const records = found.filter((record): record is Job => record !== undefined)
    await Promise.all(records.filter(record => record.state === 'running' && (!record.model || record.model_source === 'agent_meta') && typeof record.transcript_path === 'string' &&
      typeof record.agent_id === 'string' && typeof record.session_id === 'string').map(async record => {
      try {
        let transcriptPath = record.transcript_path as string
        const agentId = record.agent_id as string
        const sessionId = record.session_id as string
        const parts = transcriptPath.split(/[\\/]/)
        const filename = parts.pop() ?? ''
        const compare = (value: string) => windows ? value.toLowerCase() : value
        if (new TextEncoder().encode(transcriptPath).length > 4096 ||
            [agentId, sessionId].some(id => !id || id === '.' || id === '..' || /[\\/\x00-\x1f\x7f:]/.test(id)) ||
            !(windows ? /^[a-z]:[\\/]|^\\\\/i.test(transcriptPath) : transcriptPath.startsWith('/')) ||
            parts.some(part => part === '.' || part === '..')) return
        if (compare(filename) === compare(`${sessionId}.jsonl`)) {
          transcriptPath = [...parts, sessionId, 'subagents', `agent-${agentId}.jsonl`].join(windows ? '\\' : '/')
        } else if (compare(parts.at(-1) ?? '') !== 'subagents' || compare(filename) !== compare(`agent-${agentId}.jsonl`)) return
        const separator = windows ? /[\\/]/ : /\//
        const agentParts = transcriptPath.split(separator)
        const agentFile = agentParts.pop()!
        // Read a bounded prefix even after a running dispatcher's transcript grows large.
        const entry = (await $.fs.list(agentParts.join(windows ? '\\' : '/'))).find(entry => compare(entry.name) === compare(agentFile))
        if (!entry || entry.kind !== 'file' || entry.isLink || !Number.isSafeInteger(entry.size) || entry.size < 0) return
        const raw = await $.fs.read(transcriptPath, { length: 1 << 20 })
        if (new TextEncoder().encode(raw).length > (1 << 20)) return
        let model = ''
        for (const line of raw.split(/\r?\n/)) {
          if (!line) continue
          try {
            const event = JSON.parse(line)
            if (event?.type !== 'assistant' && event?.message?.role !== 'assistant') continue
            if ([event.sessionId, event.session_id].some(id => typeof id === 'string' && id !== sessionId) ||
                [event.agentId, event.agent_id].some(id => typeof id === 'string' && id !== agentId)) continue
            const candidate = typeof event.message?.model === 'string' ? event.message.model : event.model
            if (typeof candidate === 'string' && candidate.length > 0 && candidate.length <= 512) {
              model = candidate
              break
            }
          } catch { /* A partial final line is ignored. */ }
        }
        if (model) {
          record.model = model
          record.model_source = 'transcript'
        }
      } catch { /* Transcript reads are best effort; Windows locks leave the model empty. */ }
    }))
    return records
  } catch { return [] /* Observer read failures must not prevent Codex refreshes. */ }
}

let timerStarted = false
const reported = new Set<string>()
const detailsPaneId = 'purser-job-board'
let latestBoard: { cwd: string; board: JobBoard | undefined } | undefined
let consecutiveFailures = 0

async function reportOnce($: EngineInterface, diagnostic: string) {
  const sessionId = await $.session.id().catch(() => '<unknown>')
  if (reported.has(sessionId)) return
  reported.add(sessionId)
  try {
    await $.ui.log(`Purser job board refresh failed; turn continued unchanged. (${diagnostic})`)
  } catch { /* Observability must not block the hook. */ }
}

async function failedRefresh($: EngineInterface, diagnostic: string) {
  consecutiveFailures++
  if (consecutiveFailures >= 3) await reportOnce($, diagnostic)
}

export function registerBoard(on: On) {
  on('ui.render', { component: 'AbovePrompt' }, async ($, e, next) => {
    const prior = await next(e)
    if (e.props.hasSurvey) return prior
    let failureStep: 'board read' | 'render' = 'board read'
    let refreshFailed = false
    let diagnostic = ''
    try {
      if (!timerStarted) {
        timerStarted = true
        $.clock.every(5000, () => $.ui.invalidate('ui.render'))
      }
      const target = await $.session.cwd()
      let board: JobBoard | undefined
      try {
        board = await readBoard($, target)
        latestBoard = { cwd: target, board }
      } catch (error) {
        // A failed refresh keeps the last board on screen instead of hiding it.
        refreshFailed = true
        diagnostic = `board read: ${String(error)}`
        board = latestBoard?.cwd === target ? latestBoard.board : undefined
      }
      if (!board) {
        if (refreshFailed) await failedRefresh($, diagnostic)
        else consecutiveFailures = 0
        return prior
      }
      failureStep = 'render'
      const { Box, Text, Button } = $.ui.resolve(e)
      const content = board.summary.map((part, index) => {
        const props: Parameters<typeof Text>[0] & { key: string } = {
        key: `purser-summary-${index}`, children: part.text, color: part.color,
        dimColor: part.dimColor, wrap: 'truncate-end',
        }
        return Text(props)
      })
      const separator = { key: 'purser-summary-details-sep', children: ' · ', dimColor: true }
      content.push(Text(separator))
      content.push(Button({
        key: 'purser-board-details', label: 'details', plain: true, dimColor: true,
        onPress: async () => { await $.ui.open({ id: detailsPaneId, title: 'Jobs' }) },
      }))
      if (!prior) {
        const result = Box({ width: e.props.bodyColumns, flexDirection: 'row', flexWrap: 'nowrap', children: content })
        if (refreshFailed) await failedRefresh($, diagnostic)
        else consecutiveFailures = 0
        return result
      }
      // The engine refuses its own node under a Box with a width, so the outer row stays unsized.
      // It wraps so a narrow window moves the board below the band instead of drawing over it.
      const result = Box({
        flexDirection: 'row', flexWrap: 'wrap',
        children: [prior, Text({ children: ' · ', dimColor: true }),
          Box({ flexDirection: 'row', flexWrap: 'nowrap', flexShrink: 1, children: content })],
      })
      if (refreshFailed) await failedRefresh($, diagnostic)
      else consecutiveFailures = 0
      return result
    } catch (error) {
      await failedRefresh($, `${failureStep}: ${String(error)}`)
      return prior
    }
  })
  on('ui.render', { component: 'Pane' }, async ($, e, next) => {
    let prior
    try {
      if (e.requestId !== detailsPaneId) return await next(e)
      prior = await next(e)
      // AbovePrompt owns refreshes. A pane may have no cwd or a host cwd unrelated
      // to the bar; rereading here also races the summary with newer disk state.
      let board = latestBoard?.board
      if (!latestBoard) {
        try { board = await readBoard($, await $.session.cwd()) }
        catch { /* A restored pane can wait for the bar's first successful refresh. */ }
      }
      if (!board) return prior
      const { Box, Markdown } = $.ui.resolve(e)
      const detail = Markdown({ text: board.detail })
      return Box({ flexDirection: 'column', children: prior ? [prior, detail] : [detail] })
    } catch (error) {
      if (prior === undefined) throw error
      return prior
    }
  })
}
