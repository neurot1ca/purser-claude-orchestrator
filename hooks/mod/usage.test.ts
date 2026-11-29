import type { EngineInterface, On } from 'claude-code'
import { expect, mock, test } from 'claude-code/testing'
import { barColor, formatUsageNumber, mapSessionUsage, parseSelectedAgents, pillSvg, readCodexModel, readQuotaSnapshot, readSelectedAgents, registerUsage, terminalBar, timeElapsedTick, usageGroups } from './usage.js'
import { registerBoard } from './board.js'

const now = Date.parse('2026-10-04T12:00:00Z')
const quotaRecord = (five = 69, seven = 90) => ({ codex_quota: {
  '5h_used_pct': five, '5h_resets_at': '2026-10-04T14:30:00Z',
  '7d_used_pct': seven, '7d_resets_at': '2026-10-05T19:00:00Z', snapshot_at: '2026-10-04T11:00:00Z',
} })
const usage = {
  startedAt: now - 60_000,
  context: { tokens: 15_600, window: 200_000, percent: 42.5 },
  rateLimits: [
    { kind: 'five_hour', percentUsed: 20, resetsAt: '2026-10-04T14:40:00Z' },
    { kind: 'seven_day', percentUsed: 30, resetsAt: '2026-10-05T19:00:00Z' },
  ],
  cost: { usd: 4.32 },
}

const agentFiles = {
  indexes: [{ jobId: 'a'.repeat(64), call: 'coder', call_key: 'a'.repeat(64) }, { jobId: 'b'.repeat(64), call: 'free' }],
  jobs: [
    { jobId: 'b'.repeat(64), call: 'free', activeAgent: 'opencode', model: 'beam-free', startedAt: now / 1000 - 10 },
    { jobId: 'a'.repeat(64), call: 'coder', servedAgent: 'codex', servedModel: 'gpt-6.1-sol', model: 'original-request', startedAt: now / 1000 - 60 },
  ],
  bundles: { ['a'.repeat(64)]: { reviewer1_result: 'NO_MATERIAL_FINDING_IN_REVIEWED_SCOPE', reviewer1_provider: 'agy', reviewer1_model_requested: 'gemini-3.8-flash-high' } },
}
const selectedConfig = '[roles]\r\ncoder = "codex"\r\nreviewer = "claude"\r\n[coding]\r\ncoder_agent = "codex" # selected coder\r\n[reviewer]\r\nselected = { agent = "agy", model = "gemini-3.8-flash-high" } # selected reviewer\r\n'

test('a throwing tile leaves readable tiles visible and recovers on the next render', async () => {
  const handlers: Function[] = []
  registerUsage(((_event: string, ...args: unknown[]) => { handlers.push(args.at(-1) as Function) }) as unknown as On)
  let fail = true
  const host = {
    clock: { now: async () => now }, env: { get: async () => undefined },
    session: { cwd: async () => '/tile-error', usage: async () => usage },
    ui: { resolve: () => ({
      Box: (props: unknown) => ({ type: 'Box', props }),
      Text: (props: unknown) => ({ type: 'Text', props }),
      Svg: (props: { alt: string }) => {
        if (fail && props.alt.startsWith('$')) throw new Error('temporary tile failure')
        return { type: 'Svg', props }
      },
    }) },
  }
  const event = { surface: 'desktop', props: { hasSurvey: false, bodyColumns: 100 } }
  const first = JSON.stringify(await handlers[1]!(host, event, async () => null))
  expect(first).toContain('claude 5h')
  expect(first).not.toContain('$4.32 session cost')
  fail = false
  expect(JSON.stringify(await handlers[1]!(host, event, async () => null))).toContain('$4.32 session cost')
})

test('shows selected agents after Codex and keeps free sourced from board reads', async ($, on) => {
  const groups = usageGroups(readQuotaSnapshot([quotaRecord()], now), mapSessionUsage(usage, now), now, agentFiles, parseSelectedAgents(selectedConfig))
  expect(groups.map(group => group.map(pill => pill.id))).toEqual([
    ['claude-5h', 'claude-7d', 'claude-context'], ['codex-5h', 'codex-7d'], ['coder', 'reviewer', 'free'], ['cost'],
  ])
  expect(groups[2]!.map(pill => [pill.label, pill.value])).toEqual([
    ['coder', 'codex'], ['reviewer', 'agy · gemini-3.8-flash-high'], ['free', 'opencode · beam-free'],
  ])
  expect(groups[2]!.slice(0, 2).map(pill => pill.detail)).toEqual(['Coder selected for Purser', 'Reviewer selected for Purser'])
  expect(usageGroups({}, { quota: {} }, now, { ...agentFiles, jobs: [{ ...agentFiles.jobs[0]!, model: 'opencode/beam-free' }] })[0]![0]!.value).toBe('opencode · beam-free')
  for (const pill of groups[2]!) {
    expect(terminalBar(pill)).toBeUndefined()
    expect(pillSvg(pill)).not.toContain('height="4"')
    expect(pillSvg(pill)).toContain(`<title>${pill.detail}</title>`)
  }
  mock.clock(on)
  mock.env(on, { OS: 'Linux', OSTYPE: 'linux-gnu', HOSTTYPE: 'x86_64', HOME: '/home/test' })
  on('session.cwd', () => ({ value: '/agent-project' }))
  on('session.usage', () => ({ value: {} as unknown as Awaited<ReturnType<EngineInterface['session']['usage']>> }))
  const digest = await crypto.subtle.digest('SHA-256', new TextEncoder().encode('/agent-project'))
  const key = [...new Uint8Array(digest)].map(byte => byte.toString(16).padStart(2, '0')).join('').slice(0, 16)
  on('process.run', (_$, e) => ({ value: { isStdoutTruncated: false, isStderrTruncated: false, exitCode: 0, stdout: e.argv[0] === 'git' ? '/agent-project\n' : `${key}\n`, stderr: '' } }))
  const records = Object.fromEntries([
    ...agentFiles.indexes.map(index => [`async_jobs/${index.jobId}.json`, { ...index, project_key: key }]),
    ...agentFiles.jobs.map(job => [`codex_exec_mcp/jobs/${job.jobId}.json`, { ...job, startedAt: Date.now() / 1000 - 60 }]),
    [`bundle_artifacts/${'a'.repeat(64)}.json`, agentFiles.bundles['a'.repeat(64)]],
  ])
  const reads: string[] = []
  on('fs.list', (_$, e) => ({ value: e.path.replace(/\\/g, '/').endsWith('/.orchestrator')
    ? [{ name: 'config.toml', kind: 'file', size: selectedConfig.length, mtimeMs: 1, isLink: false }]
    : e.path.replace(/\\/g, '/').endsWith('/async_jobs') ? agentFiles.indexes.map(index => ({
    name: `${index.jobId}.json`, kind: 'file', size: 100, mtimeMs: now, isLink: false,
  })) : [] }))
  on('fs.read', (_$, e) => {
    if (e.path.replace(/\\/g, '/').endsWith('/.orchestrator/config.toml')) {
      reads.push('config.toml')
      return { value: selectedConfig }
    }
    const path = e.path.replace(/\\/g, '/').split('/purser/')[1]
    if (path === undefined) throw new Error('expected Purser state path')
    reads.push(path)
    return records[path] ? { value: JSON.stringify(records[path]) } : { deny: 'ENOENT' }
  })
  on('ui.render', { component: 'AbovePrompt' }, ($, e) => {
    const { Text } = $.ui.resolve(e)
    return Text({ children: 'base prompt' })
  })
  registerUsage(on)
  registerBoard(on)
  const ui = await $.ui.mount({
    plugin: 'usage-agents-test', surface: 'terminal', component: 'AbovePrompt',
    props: { hasSurvey: false, isCollapsed: false, isWorking: false, maxRows: 8, bodyColumns: 100, scroll: { offset: 0, bodyRows: 8 }, view: {} },
  })
  expect((await ui.find({ type: 'Text', text: /^coder codex$/ }))?.props.color).toBe('#10A37F')
  expect(await ui.find({ type: 'Text', text: /reviewer agy · gemini-3.8-flash-high/ })).toBeDefined()
  expect((await ui.find({ type: 'Text', text: /free opencode · beam-free/ }))?.props.color).toBe('#0D9488')
  expect(reads.filter(path => path === 'config.toml')).toHaveLength(1)
  expect(reads.filter(path => path !== 'config.toml').length % 6).toBe(0) // Only existing board reads on each render.
  await ui.unmount()
})

test('shows the selected reviewer agent alone when no model is selected', () => {
  const selected = parseSelectedAgents('[roles]\nreviewer = "agy"\n[reviewer]\nselected = { agent = "codex" }')
  expect(usageGroups({}, { quota: {} }, now, undefined, selected)[0]![0]!).toMatchObject({ id: 'reviewer', value: 'codex' })
})

test('omits a reviewer turned off by roles even with a selected reviewer', () => {
  const selected = parseSelectedAgents(selectedConfig.replace('reviewer = "claude"', 'reviewer = "none"'))
  expect(usageGroups({}, { quota: {} }, now, undefined, selected)[0]!.map(pill => pill.id)).toEqual(['coder'])
})

test('takes the coder from coding config and omits conflicting roles', () => {
  expect(parseSelectedAgents('[roles]\ncoder = "claude"\n[coding]\ncoder_agent = "claude"').coder).toBe('claude')
  expect(parseSelectedAgents('[roles]\ncoder = "claude"').coder).toBe('claude')
  for (const agent of ['claude', 'agy', 'opencode', 'cursor']) {
    expect(parseSelectedAgents(`[roles]\ncoder = "${agent}"`).coder).toBe(agent)
    expect(parseSelectedAgents(`[coding]\ncoder_agent = "${agent}"`).coder).toBe(agent)
  }
  expect(parseSelectedAgents('[roles]\ncoder = "codex"\n[coding]\ncoder_agent = "claude"').coder).toBeUndefined()
})

test('prefers project reviewer roles, refreshes mtime, and retries locked reads on each OS', async () => {
  for (const [os, home, cwd] of [['Windows_NT', 'C:/Users/roles', 'C:/roles'], ['Darwin', '/Users/roles', '/mac-roles'], ['Linux', '/home/roles', '/linux-roles']]) {
    const key = 'a'.repeat(16)
    let mtime = 1
    let locked = false
    let reads = 0
    let model = 'gemini-4-hydrogen'
    let raw: string | undefined
    const projectDir = `${home}/.claude/purser/projects/${key}`
    const paths: string[] = []
    const api = {
      plugin: { root: '/plugin' },
      env: { get: async (name: string) => ({ OS: os, OSTYPE: os === 'Darwin' ? 'darwin' : 'linux', HOSTTYPE: 'x86_64', HOME: os === 'Windows_NT' ? '/wrong-home' : home, USERPROFILE: home }[name]) },
      session: { cwd: async () => cwd! },
      process: { run: async (argv: readonly string[]) => ({ isStdoutTruncated: false, isStderrTruncated: false, exitCode: 0, stdout: argv[0] === 'git' ? `${cwd}\n` : `${key}\n`, stderr: '' }) },
      fs: {
        list: async (path: string) => {
          paths.push(path)
          return [{ name: path === projectDir ? 'roles.toml' : 'config.toml', kind: 'file', size: 100, mtimeMs: mtime }]
        },
        read: async (path: string) => {
          reads++
          expect(path).toBe(`${projectDir}/roles.toml`)
          if (locked) throw new Error('ERROR_SHARING_VIOLATION')
          return raw ?? `[roles]\ncoder = "codex"\n[reviewer]\nselected = { agent = "agy", model = "${model}" }`
        },
      },
    }
    expect(await readSelectedAgents(api)).toEqual({ coder: 'codex', reviewer: 'agy', model })
    await readSelectedAgents(api)
    expect(reads).toBe(1)
    model = 'gemini-4-updated'
    mtime++
    locked = true
    expect(await readSelectedAgents(api)).toEqual({})
    locked = false
    expect((await readSelectedAgents(api)).model).toBe(model)
    expect(reads).toBe(3)
    mtime++
    raw = ''
    expect(await readSelectedAgents(api)).toEqual({})
    raw = undefined
    expect((await readSelectedAgents(api)).model).toBe(model)
    expect(paths.every(path => path === projectDir)).toBe(true)
  }
})

test('falls back to global config when the project key lookup fails', async () => {
  const listed: string[] = []
  const api = {
    env: { get: async (name: string) => ({ OS: 'Linux', HOME: '/home/key-failure' }[name]) },
    session: { cwd: async () => '/key-failure' },
    process: { run: async () => { throw new Error('git unavailable') } },
    fs: {
      list: async (path: string) => {
        listed.push(path)
        return [{ name: 'config.toml', kind: 'file', size: selectedConfig.length, mtimeMs: 1 }]
      },
      read: async () => selectedConfig,
    },
  }
  expect(await readSelectedAgents(api)).toEqual({ coder: 'codex', reviewer: 'agy', model: 'gemini-3.8-flash-high' })
  expect(listed).toEqual(['/home/key-failure/.orchestrator'])
})

test('omits selections for a missing config file', async ($, on) => {
  mock.env(on, { OS: 'Linux', HOME: '/missing-config' })
  on('fs.list', () => ({ deny: 'ENOENT' }))
  on('fs.read', () => { throw new Error('must not read a missing config') })
  const selected = await readSelectedAgents($)
  expect(selected).toEqual({})
  expect(usageGroups({}, { quota: {} }, now, undefined, selected)).toEqual([])
})

test('bounds config parsing and omits unsupported or duplicate selections', () => {
  for (const raw of ['#'.repeat(65537), '[roles]\ncoder = "codex"\ncoder = "claude"', '[reviewer]\nselected = { agent = "agy", model = invalid }']) {
    expect(parseSelectedAgents(raw)).toEqual({})
  }
})

test('skips an unrelated multiline array while preserving selected agents', () => {
  const raw = '[files]\r\npaths = [\r\n "a", # first path\r\n ["b"]\r\n]\r\n' + selectedConfig
  expect(parseSelectedAgents(raw)).toEqual({ coder: 'codex', reviewer: 'agy', model: 'gemini-3.8-flash-high' })
})

test('skips unrelated multiline basic string contents including apparent role keys', () => {
  const raw = '[notes]\ntext = """\n[roles]\ncoder = "claude"\n[reviewer]\nselected = { agent = "codex" }\n"""\n' + selectedConfig
  expect(parseSelectedAgents(raw)).toEqual({ coder: 'codex', reviewer: 'agy', model: 'gemini-3.8-flash-high' })
})

test('omits only the reviewer pill when its selected table is malformed', () => {
  const selected = parseSelectedAgents(selectedConfig.replace('model = "gemini-3.8-flash-high"', 'model = invalid'))
  expect(usageGroups({}, { quota: {} }, now, undefined, selected)[0]!.map(pill => [pill.id, pill.value])).toEqual([['coder', 'codex']])
})

test('uses platform home paths, caches unchanged config, and omits locked or oversized reads', async () => {
  for (const [os, home] of [['Windows_NT', 'C:\\Users\\pill-test\\'], ['Darwin', '/Users/pill-test/'], ['Linux', '/home/pill-test/']] satisfies [string, string][]) {
    let reads = 0
    let mtime = 1
    let size = selectedConfig.length
    let locked = false
    const paths: string[] = []
    const api = {
      env: { get: async (name: string) => name === 'OS' ? os : name === (os === 'Windows_NT' ? 'USERPROFILE' : 'HOME') ? home : '/wrong-home' },
      fs: {
        list: async () => [{ name: 'config.toml', kind: 'file', size, mtimeMs: mtime }],
        read: async (path: string) => {
          reads++
          paths.push(path)
          if (locked) throw new Error('ERROR_SHARING_VIOLATION')
          return selectedConfig
        },
      },
    }
    expect((await readSelectedAgents(api)).coder).toBe('codex')
    expect((await readSelectedAgents(api)).reviewer).toBe('agy')
    expect(reads).toBe(1)
    expect(paths).toEqual([`${home.replace(/[\\/]+$/, '')}/.orchestrator/config.toml`])
    mtime++
    locked = true
    expect(await readSelectedAgents(api)).toEqual({})
    expect(reads).toBe(2)
    size = 65537
    expect(await readSelectedAgents(api)).toEqual({})
    expect(reads).toBe(2)
    size = selectedConfig.length
    locked = false
    expect((await readSelectedAgents(api)).reviewer).toBe('agy')
    expect(reads).toBe(3)
  }
})

test('omits free when OpenCode has not run in the last seven days', () => {
  const files = { ...agentFiles, jobs: agentFiles.jobs.map(job => job.activeAgent === 'opencode' ? { ...job, startedAt: now / 1000 - 7 * 86400 - 1 } : job) }
  expect(usageGroups({}, { quota: {} }, now, files)).toEqual([])
})

test('formats compact counts and applies all quota bar thresholds', () => {
  expect(formatUsageNumber(15_600)).toBe('15.6k')
  expect(formatUsageNumber(954_200)).toBe('954.2k')
  expect(formatUsageNumber(1_250_000)).toBe('1.25M')
  expect([69, 70, 89, 90].map(barColor)).toEqual(['#279b69', '#d6a900', '#d6a900', '#dc4c4c'])
})

test('places the time-elapsed marker from window elapsed time', () => {
  expect(timeElapsedTick(2.5 * 60 * 60_000, 5 * 60 * 60_000)).toBe(0.5)
  expect(timeElapsedTick(10, 5)).toBe(0)
  expect(timeElapsedTick(-5, 5)).toBe(1)
})

test('maps session usage fields and keeps Claude, Codex, then cost groups', () => {
  const session = mapSessionUsage(usage, now)
  const groups = usageGroups(readQuotaSnapshot([quotaRecord()], now), session, now)
  expect(session.contextFill).toBe(42.5)
  expect(session.cost).toBe(4.32)
  expect(groups.map(group => group.map(pill => pill.id))).toEqual([
    ['claude-5h', 'claude-7d', 'claude-context'], ['codex-5h', 'codex-7d'], ['cost'],
  ])
  expect(groups[0]![0]!.detail).toContain('context 42.5%')
  expect(groups[0]![2]!).toMatchObject({ value: '43%', percent: 42.5 })
  expect(terminalBar(groups[0]![2]!)).toBe('████░░░░░░')
  expect(groups[2]![0]!.detail).toContain('summed over priced API responses')
  expect(groups.flat().some(pill => ['input', 'output', 'cache'].includes(pill.id))).toBe(false)
})

test('uses brand colors and marks the first Claude and Codex pill in SVG', () => {
  const session = mapSessionUsage(usage, now)
  const groups = usageGroups(readQuotaSnapshot([quotaRecord()], now), session, now)
  expect(groups[0]!.map(pill => pill.color)).toEqual(['#d97757', '#d97757', '#d97757'])
  expect(groups[1]!.map(pill => pill.color)).toEqual(['#6b7cff', '#6b7cff'])
  expect(groups[2]![0]!.color).toBe('#bd922e')
  expect(pillSvg(groups[0]![0]!)).toContain('data-brand-mark="claude"')
  expect(pillSvg(groups[1]![0]!)).toContain('data-brand-mark="codex"')
  expect(pillSvg(groups[0]![1]!)).not.toContain('data-brand-mark=')
  expect(pillSvg(groups[1]![1]!)).not.toContain('data-brand-mark=')
})

test('hides cost and Claude quota pills when session usage omits their sources', () => {
  const session = mapSessionUsage({ context: { window: 200_000 }, rateLimits: [] } as unknown as Awaited<ReturnType<EngineInterface['session']['usage']>>, now)
  expect(session.cost).toBeUndefined()
  expect(session.contextFill).toBeUndefined()
  expect(session.quota).toEqual({ fiveHour: undefined, sevenDay: undefined })
  expect(usageGroups({}, session, now)).toEqual([])
})

test('selects the newest Codex artifact with quota and stops at twenty files', () => {
  const found = readQuotaSnapshot([{}, JSON.stringify(quotaRecord(55, 65)), quotaRecord(75, 85)], now)
  expect(found.fiveHour?.percent).toBe(55)
  expect(readQuotaSnapshot(Array.from({ length: 20 }, () => ({})).concat([quotaRecord()]), now)).toEqual({})
})

test('shows reset windows as renewed and keeps invalid windows hidden', () => {
  const expired = quotaRecord(69, 90)
  expired.codex_quota['5h_resets_at'] = '2026-10-04T11:59:59Z'
  const codex = readQuotaSnapshot([expired], now)
  const claude = mapSessionUsage({ context: { percent: 42.5 }, rateLimits: [
    { kind: 'five_hour', percentUsed: 20, resetsAt: '2026-10-04T11:59:59Z' },
    { kind: 'seven_day', percentUsed: 30, resetsAt: '2026-10-04T14:00:00Z' },
  ] }, now)
  const codexPills = usageGroups(codex, { quota: { fiveHour: undefined, sevenDay: undefined } }, now)[0]
  if (!codexPills) throw new Error('expected Codex pills')
  const codexPill = codexPills[0]
  if (!codexPill) throw new Error('expected Codex pill')
  const claudePill = usageGroups({}, claude, now)[0]![0]
  if (!claudePill) throw new Error('expected claudePill')
  expect(codexPill).toMatchObject({
    id: 'codex-5h', value: '0%', percent: 0,
    detail: 'codex 5h quota renewed; no usage recorded since the reset',
  })
  expect(codexPill.tick).toBeUndefined()
  expect(codexPill.countdown).toBeUndefined()
  expect(codexPills.map(pill => pill.id)).toEqual(['codex-5h', 'codex-7d'])
  expect(claudePill).toMatchObject({
    id: 'claude-5h', value: '0%', percent: 0,
    detail: 'claude 5h quota renewed; no usage recorded since the reset; context 42.5%',
  })
  expect(claudePill.tick).toBeUndefined()
  expect(claudePill.countdown).toBeUndefined()

  const invalid = quotaRecord()
  invalid.codex_quota['5h_used_pct'] = 101
  invalid.codex_quota['5h_resets_at'] = 'not a reset date'
  invalid.codex_quota['7d_used_pct'] = Number.NaN
  const invalidPills = usageGroups(readQuotaSnapshot([invalid], now), { quota: { fiveHour: undefined, sevenDay: undefined } }, now)
  expect(invalidPills).toEqual([])

  const futurePill = usageGroups(readQuotaSnapshot([quotaRecord()], now), { quota: { fiveHour: undefined, sevenDay: undefined } }, now)[0]![0]
  if (!futurePill) throw new Error('expected futurePill')
  expect(futurePill).toMatchObject({ id: 'codex-5h', value: '69%', percent: 69, countdown: '2h 30m', tick: 0.5 })
  expect(futurePill.detail).toBe('codex 5h quota 69.0% used; resets in 2h 30m')
})

test('uses a dark theme media query and an interactive title in each SVG', () => {
  const pill = usageGroups({}, mapSessionUsage(usage, now), now)[0]![0]
  if (!pill) throw new Error('expected pill')
  const svg = pillSvg(pill)
  expect(svg).toContain('@media(prefers-color-scheme:dark)')
  expect(svg).toContain('<title>')
  expect(svg).toContain('2h 40m')
  expect(svg).toContain('stroke-width="1.4"')
})

test('steps aside for surveys before reading usage or artifacts', async ($, on) => {
  mock.clock(on)
  let read = false
  on('session.usage', () => { read = true; return { deny: 'unexpected usage read' } })
  on('fs.list', () => { read = true; return { deny: 'unexpected read' } })
  on('ui.render', { component: 'AbovePrompt' }, ($, e) => {
    const { Text } = $.ui.resolve(e)
    return Text({ children: 'base prompt' })
  })
  registerUsage(on)
  const ui = await $.ui.mount({
    plugin: 'usage-survey-test', surface: 'terminal', component: 'AbovePrompt',
    props: { hasSurvey: true, isCollapsed: false, isWorking: false, maxRows: 8, bodyColumns: 80, scroll: { offset: 0, bodyRows: 8 }, view: {} },
  })
  expect(read).toBe(false)
  await ui.unmount()
})

test('draws valid Svg pills on desktop and keeps another mod drawing', async ($, on) => {
  mock.clock(on)
  mock.env(on, { OS: 'Linux', HOME: '/home/test' })
  on('session.usage', () => ({ value: usage }))
  on('fs.list', () => ({ deny: 'ENOENT' }))
  on('ui.render', { component: 'AbovePrompt' }, ($, e) => {
    const { Text } = $.ui.resolve(e)
    return Text({ children: 'Other mod status' })
  })
  registerUsage(on)
  const ui = await $.ui.mount({
    plugin: 'usage-desktop-test', surface: 'desktop', component: 'AbovePrompt',
    props: { hasSurvey: false, isCollapsed: false, isWorking: false, maxRows: 8, bodyColumns: 100, scroll: { offset: 0, bodyRows: 8 }, view: {} },
  })
  expect((await ui.find({ type: 'Text', text: 'Other mod status' }))?.text).toBe('Other mod status')
  const svg = await ui.find({ type: 'Svg' })
  expect(typeof svg?.props.source === 'string' && svg.props.source.startsWith('<svg')).toBe(true)
  expect(typeof svg?.props.alt === 'string' && svg.props.alt.length > 0).toBe(true)
  await ui.unmount()
})

test('keeps another mod drawing and uses the terminal fallback', async ($, on) => {
  mock.clock(on)
  mock.env(on, { OS: 'Linux', HOME: '/home/test' })
  on('session.usage', () => ({ value: {
    ...usage,
    rateLimits: usage.rateLimits.map(limit => ({ ...limit, resetsAt: new Date(Date.now() + 60 * 60_000).toISOString() })),
  } }))
  on('fs.list', () => ({ deny: 'ENOENT' }))
  on('ui.render', { component: 'AbovePrompt' }, ($, e) => {
    const { Text } = $.ui.resolve(e)
    return Text({ children: 'Other mod status' })
  })
  registerUsage(on)
  const ui = await $.ui.mount({
    plugin: 'usage-terminal-test', surface: 'terminal', component: 'AbovePrompt',
    props: { hasSurvey: false, isCollapsed: false, isWorking: false, maxRows: 8, bodyColumns: 100, scroll: { offset: 0, bodyRows: 8 }, view: {} },
  })
  expect((await ui.find({ type: 'Text', text: 'Other mod status' }))?.text).toBe('Other mod status')
  expect(await ui.find({ type: 'Svg' })).toBeUndefined()
  expect(await ui.find({ type: 'Text', text: /5h/ })).toBeDefined()
  expect(await ui.find({ type: 'Text', text: /✻/ })).toBeDefined()
  expect(await ui.find({ type: 'Text', text: /\$4.32/ })).toBeDefined()
  const claude = usageGroups({}, mapSessionUsage(usage, now), now)[0]![0]
  if (!claude) throw new Error('expected claude')
  expect(terminalBar(claude)).toContain('│')
  expect(terminalBar(claude)).toContain('█')
  expect(terminalBar(claude)).toContain('░')
  await ui.unmount()
})

test('reads Codex quota from an older artifact when the newest is locked', async ($, on) => {
  mock.clock(on)
  mock.env(on, { OS: 'Linux', HOME: '/home/test', PURSER_STATE_DIR: '/shared/purser-state' })
  on('session.usage', () => ({ value: { context: { window: 200_000 }, rateLimits: [] } as unknown as Awaited<ReturnType<EngineInterface['session']['usage']>> }))
  const newest = `${'a'.repeat(64)}.json`
  const prior = `${'b'.repeat(64)}.json`
  const reads: string[] = []
  const listed: string[] = []
  on('fs.list', (_$, e) => {
    listed.push(e.path)
    return ({ value: [
    { name: newest, kind: 'file', size: 50, mtimeMs: 20, isLink: false },
    { name: prior, kind: 'file', size: 50, mtimeMs: 10, isLink: false },
    ] })
  })
  on('fs.read', (_$, e) => {
    reads.push(e.path)
    const snapshot = quotaRecord(55, 65)
    snapshot.codex_quota['5h_resets_at'] = new Date(Date.now() + 60 * 60_000).toISOString()
    snapshot.codex_quota['7d_resets_at'] = new Date(Date.now() + 24 * 60 * 60_000).toISOString()
    return e.path.endsWith(newest) ? { deny: 'ERROR_SHARING_VIOLATION' } : { value: JSON.stringify(snapshot) }
  })
  on('ui.render', { component: 'AbovePrompt' }, ($, e) => {
    const { Text } = $.ui.resolve(e)
    return Text({ children: 'base prompt' })
  })
  registerUsage(on)
  const ui = await $.ui.mount({
    plugin: 'usage-codex-test', surface: 'terminal', component: 'AbovePrompt',
    props: { hasSurvey: false, isCollapsed: false, isWorking: false, maxRows: 8, bodyColumns: 100, scroll: { offset: 0, bodyRows: 8 }, view: {} },
  })
  expect(listed).toHaveLength(2)
  expect(listed.some(path => path.replace(/\\/g, '/').toLowerCase().endsWith('/shared/purser-state/bundle_artifacts'))).toBe(true)
  expect(reads.map(path => path.split(/[\\/]/).at(-1))).toEqual([newest, prior])
  expect(await ui.find({ type: 'Text', text: /codex 5h/ })).toBeDefined()
  expect(await ui.find({ type: 'Text', text: />_/ })).toBeDefined()
  await ui.unmount()
})

test('omits the Codex model pill while preserving quota pills and their brand mark', () => {
  const codex = { ...readQuotaSnapshot([quotaRecord()], now), model: 'gpt-6.1-terra', effort: 'medium' }
  const groups = usageGroups(codex, { quota: {} }, now)
  expect(groups[0]!.map(pill => pill.id)).toEqual(['codex-5h', 'codex-7d'])
  expect(groups[0]![0]!.brandMark).toBe('codex')
  expect(usageGroups({ ...codex, fiveHour: undefined, sevenDay: undefined }, { quota: {} }, now)).toEqual([])
})

test('colors role pills by agent case-insensitively with a neutral fallback', () => {
  for (const [agent, color] of [
    ['Claude', '#D97757'], ['CODEX', '#10A37F'], ['Gemini', '#8E75B2'],
    ['AGY', '#8E75B2'], ['OpenCode', '#0D9488'], ['Cursor', '#2563EB'], ['other', '#788797'],
  ]) {
    const pills = usageGroups({}, { quota: {} }, now, agentFiles, { coder: agent, reviewer: agent })[0]
    if (!pills) throw new Error('expected pills')
    expect(pills.map(pill => pill.color)).toEqual([color, color, '#0D9488'])
    expect(pillSvg(pills[0]!)).toContain(`fill:${color}22`)
  }
})

test('shows the latest artifact model and effort in the coder pill with its selected agent color', () => {
  const codex = readCodexModel(['invalid json', JSON.stringify({ model: 'gpt-6.1-sol', effort: 'medium' }), { model: 'older-model' }])
  const pills = usageGroups(codex, { quota: {} }, now, undefined, { coder: 'codex' })[0]
  if (!pills) throw new Error('expected pills')
  expect(pills).toHaveLength(1)
  expect(pills[0]!).toMatchObject({
    id: 'coder', label: 'coder', value: 'gpt-6.1-sol · medium', color: '#10A37F',
    detail: 'Coder selected for Purser; latest model gpt-6.1-sol',
  })
  expect(usageGroups({ model: 'gpt-6.1-sol' }, { quota: {} }, now, undefined, { coder: 'codex' })[0]![0]!.value).toBe('gpt-6.1-sol')
})

test('falls back to the selected coder name when no artifact model is known', () => {
  const codex = readCodexModel(['invalid json', { model: '' }])
  expect(usageGroups(codex, { quota: {} }, now, undefined, { coder: 'codex' })[0]![0]!).toMatchObject({
    id: 'coder', value: 'codex', color: '#10A37F', detail: 'Coder selected for Purser',
  })
})

test('keeps the selected Claude name when a Codex artifact model is present', () => {
  expect(usageGroups({ model: 'gpt-6.1-sol', effort: 'medium' }, { quota: {} }, now, undefined, { coder: 'claude' })[0]![0]!).toMatchObject({
    id: 'coder', value: 'claude', color: '#D97757', detail: 'Coder selected for Purser',
  })
})

test('keeps the desktop pill band below the board across refreshes and optional read failures', { plugins: [{
  name: 'refresh-observer', tier: 'prepend',
  register(on) {
    on('clock.every', async ($, e, next) => {
      await $.ui.log('fixture refresh timer')
      return next(e)
    })
  },
}] }, async ($, on) => {
  const clock = mock.clock(on)
  mock.env(on, { OS: 'Linux', OSTYPE: 'linux-gnu', HOSTTYPE: 'x86_64', HOME: '/home/pill-refresh', PURSER_STATE_DIR: '/refresh-state' })
  const repo = '/pill-refresh'
  const digest = await crypto.subtle.digest('SHA-256', new TextEncoder().encode(repo))
  const key = [...new Uint8Array(digest)].map(byte => byte.toString(16).padStart(2, '0')).join('').slice(0, 16)
  const id = 'a'.repeat(64)
  let phase = 'healthy'
  let timers = 0
  on('ui.log', (_$, e) => { if (e.text === 'fixture refresh timer') timers++; return { value: undefined } })
  let release: (() => void) | undefined
  let configReads = 0
  on('process.run', (_$, e) => ({ value: { isStdoutTruncated: false, isStderrTruncated: false, exitCode: 0, stdout: e.argv[0] === 'git' ? `${repo}\n` : key, stderr: '' } }))
  on('session.cwd', () => ({ value: repo }))
  on('session.usage', () => phase === 'healthy' ? { value: usage } : { deny: 'temporary session usage failure' })
  on('fs.list', (_$, e) => {
    const path = e.path.replace(/\\/g, '/')
    if (path.endsWith('/.orchestrator')) return { value: [{ name: 'config.toml', kind: 'file', size: selectedConfig.length, mtimeMs: phase === 'healthy' ? 1 : 2 }] as unknown as Awaited<ReturnType<EngineInterface['fs']['list']>> }
    if (path.endsWith('/async_jobs') && phase === 'locked') return { deny: 'ERROR_SHARING_VIOLATION' }
    if (path.endsWith('/async_jobs') || path.endsWith('/bundle_artifacts')) return { value: [{ name: `${id}.json`, kind: 'file', size: 100, mtimeMs: 1 }] as unknown as Awaited<ReturnType<EngineInterface['fs']['list']>> }
    return { value: [] }
  })
  on('fs.read', async (_$, e) => {
    const path = e.path.replace(/\\/g, '/')
    if (path.endsWith('/.orchestrator/config.toml')) {
      configReads++
      const config = phase === 'healthy' || phase === 'pending' ? selectedConfig : selectedConfig.replace('gemini-3.8-flash-high', 'gemini-4-hydrogen')
      if (phase === 'pending') await new Promise<void>(resolve => { release = resolve })
      if (phase === 'locked') return { deny: 'ERROR_SHARING_VIOLATION' }
      return { value: config }
    }
    if (path.includes('/async_jobs/')) return { value: JSON.stringify({ jobId: id, call: 'coder', call_key: id, project_key: key }) }
    if (path.includes('/codex_exec_mcp/jobs/')) return { value: JSON.stringify({ jobId: id, call: 'coder', state: 'RUNNING', label: 'refresh job', startedAt: Date.now() / 1000, acceptedAt: Date.now() / 1000 }) }
    if (path.includes('/bundle_artifacts/')) return { value: JSON.stringify(quotaRecord(55, 65)) }
    return { deny: 'ENOENT' }
  })
  on('ui.render', { component: 'AbovePrompt' }, ($, e) => {
    const { Text } = $.ui.resolve(e)
    return Text({ children: '.' })
  })
  // Mount the actual plugin: hooks/register.ts supplies the production mod order.
  const ui = await $.ui.mount({
    plugin: 'purser', surface: 'desktop', component: 'AbovePrompt',
    props: { hasSurvey: false, isCollapsed: false, isWorking: false, maxRows: 20, bodyColumns: 40, scroll: { offset: 0, bodyRows: 20 }, view: {} },
  })
  for (const nextPhase of ['healthy', 'pending', 'retry', 'locked', 'recovered']) {
    phase = nextPhase
    if (phase !== 'healthy') await clock.advance(5000)
    const tree = await ui.find({ type: 'Box' })
    if (!tree) throw new Error('expected rendered tree')
    const nodes: (typeof tree)[] = []
    const visit = (node: NonNullable<typeof tree>) => { nodes.push(node); for (const child of node.children ?? []) visit(child as NonNullable<typeof tree>) }
    visit(tree)
    const band = nodes.find(node => node.props?.key === 'purser-usage-band')
    expect(nodes.find(node => node.type === 'Svg' && typeof node.props.alt === 'string' && node.props.alt.startsWith('codex 5h'))?.props.source).toContain('height="24"')
    expect(await ui.find({ type: 'Button', key: 'purser-board-details' })).toBeDefined()
    expect(band?.props).toMatchObject({ width: 40, flexDirection: 'row', flexWrap: 'wrap' })
    expect(band?.children.every(node => typeof node === 'object' && node !== null && 'props' in node && typeof node.props === 'object' && node.props !== null && 'flexShrink' in node.props && node.props.flexShrink === 0)).toBe(true)
    if (phase === 'pending') {
      expect(configReads).toBe(2)
    }
    if (phase === 'retry') {
      expect(configReads).toBe(3)
      expect(nodes.find(node => node.type === 'Svg' && node.props.alt === 'Reviewer selected for Purser')?.props.source).toContain('gemini-4-hydrogen')
      release!()
    }
    if (phase === 'recovered') {
      const reviewer = nodes.find(node => node.type === 'Svg' && node.props.alt === 'Reviewer selected for Purser')
      expect(reviewer?.props.source).toContain('gemini-4-hydrogen')
    }
  }
  expect(timers).toBe(5) // One shared refresh at mount and each of four advances.
  await ui.unmount()
})

test('ellipsizes long pill values at narrow widths without scaling the SVG font or height', () => {
  const pill = usageGroups({}, { quota: {} }, now, undefined, { reviewer: 'agy', model: 'gemini-' + 'long-model-name-'.repeat(8) })[0]![0]
  if (!pill) throw new Error('expected pill')
  const svg = pillSvg(pill, 240)
  expect(Number(/<svg[^>]* width="(\d+)"/.exec(svg)?.[1]) <= 240).toBe(true)
  expect(svg).toContain('height="24"')
  expect(svg).toContain('font-size="12" font-weight="700"')
  expect(svg).toContain('…</text>')
  expect(svg).not.toContain('scale(')
  expect(pillSvg(pill)).toContain(pill.value)
})
