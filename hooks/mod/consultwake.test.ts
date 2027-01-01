import type { EngineInterface, On } from 'claude-code'
import { expect, test } from 'claude-code/testing'
import { register } from '../register.js'
import { resetAutoCompactForTests } from './autocompact.js'
import { CONSULT_WAKE_MARKER, noteConsultSkill } from './consultwake.js'

function engine(statuses: string[], failSubmit = false) {
  resetAutoCompactForTests()
  type Hook = ($: EngineInterface, e: unknown, next: (e: unknown) => object) => Promise<unknown>
  const handlers = new Map<string, Hook>()
  register(((event: string, ...args: unknown[]) => {
    if (args.length === 1) {
      expect(handlers.has(event)).toBe(false)
      handlers.set(event, args[0] as Hook)
    }
    return { catch: () => undefined }
  }) as unknown as On)
  const calls: string[][] = []
  const submissions: string[] = []
  const timers: { delay: number; fire: () => Promise<void> }[] = []
  let beforeReady: (() => Promise<unknown>) | undefined
  const env: Record<string, string> = { OS: 'Windows_NT', PROCESSOR_ARCHITECTURE: 'AMD64', PURSER_AUTO_COMPACT_TOKENS: 'off' }
  const api = {
    plugin: { root: 'C:/test' },
    env: { get: async (name: string) => env[name] },
    session: { cwd: async () => 'C:/repo with space', id: async () => 'session-a' },
    process: { run: async (argv: string[]) => {
      if (argv[1] !== 'consult-wake') return { exitCode: 0, stdout: '' }
      calls.push(argv)
      if (argv.includes('--release')) return { exitCode: 0, stdout: 'none\n' }
      const status = statuses.shift()
      if (status === 'error') throw new Error('helper unavailable')
      if (status === 'ready') await beforeReady?.()
      return { exitCode: 0, stdout: (status ?? 'none') + '\n' }
    } },
    clock: {
      now: async () => 0,
      after: (delay: number, fire: () => Promise<void>) => { timers.push({ delay, fire }) },
    },
    prompt: { submit: async ({ text }: { text: string }) => {
      submissions.push(text)
      if (failSubmit) throw new Error('submit rejected')
    } },
  } as unknown as EngineInterface
  const prior = { additionalContext: ['existing context'] }
  const dispatch = (event: string, data: unknown) => handlers.get(event)!(api, data, () => prior)
  return {
    calls, submissions, timers, prior,
    beforeReady: (callback: () => Promise<unknown>) => { beforeReady = callback },
    tick: () => timers.shift()!.fire(),
    start: () => dispatch('classic.SessionStart', { session_id: 'session-a', cwd: 'C:/repo with space', source: 'resume' }),
    prompt: (text: string) => dispatch('prompt.submit', { text }),
    complete: () => dispatch('turn.complete', { turnId: 'turn', isAborted: false }),
  }
}

test('real registration wakes once after a consult finishes while idle', async () => {
  const e = engine(['pending', 'ready', 'none'])
  await e.prompt('/purser:consult question')
  await e.complete()
  await e.tick()
  expect(e.timers[0]?.delay).toBe(10_000)
  await e.tick()
  await e.tick()
  expect(e.submissions).toEqual([CONSULT_WAKE_MARKER])
  expect(e.calls[0]?.slice(0, 6)).toEqual([
    'C:/test/bin/purser-hook-windows-amd64.exe', 'consult-wake', '--cwd', 'C:/repo with space', '--session', 'session-a',
  ])
  expect(e.timers).toEqual([])
})

test('a successful consult Skill schedules the same idle wake', async () => {
  const e = engine(['ready', 'none'])
  noteConsultSkill()
  await e.complete()
  await e.tick()
  await e.tick()
  expect(e.submissions).toEqual([CONSULT_WAKE_MARKER])
  expect(e.timers).toEqual([])
})

test('never polls the helper while a turn is busy', async () => {
  const e = engine(['ready', 'none'])
  await e.start()
  await e.prompt('ordinary user prompt')
  await e.tick()
  expect(e.calls).toEqual([])
  expect(e.timers[0]?.delay).toBe(10_000)
  await e.complete()
  await e.tick()
  await e.tick()
  expect(e.submissions).toEqual([CONSULT_WAKE_MARKER])
})

test('none leaves no timer armed', async () => {
  const e = engine(['none'])
  await e.start()
  await e.tick()
  expect(e.calls.length).toBe(1)
  expect(e.submissions).toEqual([])
  expect(e.timers).toEqual([])
})

test('a rejected submit releases the matching claim', async () => {
  const e = engine(['ready', 'none'], true)
  await e.start()
  await e.tick()
  expect(e.submissions).toEqual([CONSULT_WAKE_MARKER])
  expect(e.calls[1]).toEqual([...e.calls[0]!, '--release'])
  await e.tick()
})

test('a turn that starts during the helper releases the claim without submitting', async () => {
  const e = engine(['ready', 'none'])
  e.beforeReady(() => e.prompt('a turn began during the helper call'))
  await e.start()
  await e.tick()
  expect(e.submissions).toEqual([])
  expect(e.calls[1]).toEqual([...e.calls[0]!, '--release'])
  await e.complete()
  await e.tick()
})

test('a helper failure leaves the existing handler result and idle timers alone', async () => {
  const e = engine(['error'])
  expect(await e.start()).toBe(e.prior)
  await e.tick()
  expect(e.calls.length).toBe(1)
  expect(e.submissions).toEqual([])
  expect(e.timers).toEqual([])
})
