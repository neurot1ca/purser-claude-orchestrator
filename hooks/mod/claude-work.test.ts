import type { ResultOf } from 'claude-code'
import { expect, test } from 'claude-code/testing'

test('Claude work lifecycle forwards events and preserves prior hook results', async ($, on) => {
  const forwarded: string[] = []
  const timeouts: number[] = []
  on('env.get', (_$, e) => ({ value: e.name === 'OS' ? 'Windows_NT' : e.name === 'PROCESSOR_ARCHITECTURE' ? 'AMD64' : undefined }))
  on('process.run', (_$, e) => {
    forwarded.push(JSON.parse(e.init!.stdin!).hook_event_name)
    timeouts.push(e.init!.timeoutMs!)
    expect(e.argv).toEqual([expect.stringContaining('purser-hook-windows-amd64.exe'), 'claude-work'])
    return { value: { isStdoutTruncated: false, isStderrTruncated: false, exitCode: 0, stdout: '', stderr: '' } }
  })
  on('classic.SubagentStart', () => ({ additionalContext: ['prior start'] }))
  on('classic.SubagentStop', () => ({ block: 'prior stop' }))
  on('classic.SessionEnd', (): ResultOf['classic.SessionEnd'] & { additionalContext: string[] } => ({ additionalContext: ['prior end'] }))

  const start = await $.classic.SubagentStart({ hook_event_name: 'SubagentStart', session_id: 's', cwd: '/repo', agent_id: 'a', agent_type: 'dispatcher' } as unknown as Parameters<typeof $.classic.SubagentStart>[0])
  const stop = await $.classic.SubagentStop({ hook_event_name: 'SubagentStop', session_id: 's', cwd: '/repo', agent_id: 'a' } as unknown as Parameters<typeof $.classic.SubagentStop>[0])
  const end = await $.classic.SessionEnd({ hook_event_name: 'SessionEnd', session_id: 's', cwd: '/repo', reason: 'exit' } as unknown as Parameters<typeof $.classic.SessionEnd>[0])

  expect(start.additionalContext).toEqual(['prior start'])
  expect(stop.block).toBe('prior stop')
  expect('additionalContext' in end ? end.additionalContext : undefined).toEqual(['prior end'])
  expect(forwarded).toEqual(['SubagentStart', 'SubagentStop', 'SessionEnd'])
  expect(timeouts).toEqual([2000, 2000, 700])
})

test('Claude work observer failure is logged and leaves hook decisions intact', async ($, on) => {
  const logs: string[] = []
  on('env.get', (_$, e) => ({ value: e.name === 'OS' ? 'Windows_NT' : e.name === 'PROCESSOR_ARCHITECTURE' ? 'AMD64' : undefined }))
  on('process.run', () => ({ deny: 'observer unavailable' }))
  on('ui.log', (_$, e) => { logs.push(e.text); return { value: undefined } })
  on('classic.SubagentStop', () => ({ block: 'existing decision' }))
  expect((await $.classic.SubagentStop({ hook_event_name: 'SubagentStop', session_id: 's' } as unknown as Parameters<typeof $.classic.SubagentStop>[0])).block).toBe('existing decision')
  expect(logs).toEqual(['Claude work observation failed; hook decision continued unchanged.'])
})

