import type { EngineInterface } from 'claude-code'
import { sessionIsIdle } from './autocompact.js'
import { hookBinary } from './project-key.js'

export const CONSULT_WAKE_MARKER = '⚓ consult ✓'
const POLL_MS = 10_000
const owner = Math.random().toString(36).slice(2)
let sequence = 0
let requested = false
let scheduled = false
let recheck = false

export function noteConsultPrompt(text: string) {
  if (/^\/purser:consult(?:\s|$)/u.test(text)) requested = true
}

export function noteConsultSkill() { requested = true }

export function consultTurnComplete($: EngineInterface) {
  if (!requested) return
  requested = false
  scheduleConsultWake($)
}

export function scheduleConsultWake($: EngineInterface, delay = 1) {
  if (scheduled) { recheck = true; return }
  try {
    scheduled = true
    $.clock.after(delay, async () => {
      let again = false
      try {
        if (!sessionIsIdle()) { again = true; return }
        const [cwd, session, binary] = await Promise.all([$.session.cwd(), $.session.id(), hookBinary($)])
        if (!sessionIsIdle()) { again = true; return }
        const argv = [binary, 'consult-wake', '--cwd', cwd, '--session', session, '--token', `${owner}-${++sequence}`]
        const result = await $.process.run(argv, { cwd, timeoutMs: 30_000 })
        if (result.exitCode !== 0) return
        const status = result.stdout.trim()
        again = status === 'pending' || status === 'ready'
        if (status !== 'ready') return
        try {
          if (!sessionIsIdle()) throw new Error('session became busy')
          await $.prompt.submit({ text: CONSULT_WAKE_MARKER })
        } catch {
          await $.process.run([...argv, '--release'], { cwd, timeoutMs: 30_000 })
        }
      } catch { /* Consult delivery is observational. */ }
      finally {
        scheduled = false
        const repeat = again || recheck
        recheck = false
        if (repeat) scheduleConsultWake($, POLL_MS)
      }
    })
  } catch { scheduled = false }
}
