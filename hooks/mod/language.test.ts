import type { On, ResultOf } from 'claude-code'
import { expect, mock, test } from 'claude-code/testing'

const facts = { model: 'claude-sonnet-4-6', promptModel: 'claude-sonnet-4-6', outputStyle: null, tools: [], traits: [], surfaces: [] }
const prior = { sections: [
  { id: 'fixture:shared', text: 'Shared context', scope: 'shared' },
  { id: 'fixture:session', text: 'Session context', scope: 'session' },
] } satisfies ResultOf['prompt.compose']

function fixture(on: On, cwd: string, language: string, root = '/repo', os = 'Linux') {
  const state = { language, gitCalls: 0, reads: [] as string[], readFailure: false, gitFailure: false }
  mock.env(on, { OS: os, OSTYPE: os === 'Darwin' ? 'darwin' : os === 'Linux' ? 'linux' : '', HOSTTYPE: 'x86_64', PURSER_STATE_DIR: '/state', HOME: '/home', USERPROFILE: 'C:/Users/test' })
  on('session.cwd', () => ({ value: cwd }))
  on('process.run', (_$, e) => {
    expect(e.init!.cwd).toBe(cwd)
    if (e.argv[0] === 'git') {
      expect(e.argv).toEqual(['git', 'rev-parse', '--show-toplevel'])
      expect(e.init!.timeoutMs!).toBe(10_000)
      state.gitCalls++
      if (state.gitFailure && state.gitCalls === 1) return { value: { isStdoutTruncated: false, isStderrTruncated: false, exitCode: 1, stdout: '', stderr: '' } }
      return { value: { isStdoutTruncated: false, isStderrTruncated: false, exitCode: 0, stdout: `${root}\n`, stderr: '' } }
    }
    expect(e.argv[1]).toBe('project-key')
    expect(e.init!.timeoutMs!).toBe(1000)
    return { value: { isStdoutTruncated: false, isStderrTruncated: false, exitCode: 0, stdout: os === 'Windows_NT' ? '9b13f1fe3041fb36\n' : '816fc349d3faebf8\n', stderr: '' } }
  })
  on('fs.read', (_$, e) => {
    state.reads.push(e.path.replace(/\\/g, '/').replace(/^[A-Za-z]:/, ''))
    if (state.readFailure) return { deny: 'fixture read failure' }
    return { value: `# Purser handoff\r\n## Goal\r\nUser language: ${state.language}\r\n## State\r\nContinue\r\n` }
  })
  on('prompt.compose', () => prior)
  return state
}

test('appends the Turkish session instruction after every prior section', async ($, on) => {
  const state = fixture(on, '/language-turkish', 'Turkish')
  expect(await $.prompt.compose(facts)).toEqual({ sections: [...prior.sections,
    { id: 'purser:language', text: 'Reply to the user in Turkish.', scope: 'session' },
  ] })
  expect(state.reads).toEqual(['/state/projects/816fc349d3faebf8/telemetry/purser-handoff.md'])
})

test('English leaves the composed prompt unchanged', async ($, on) => {
  fixture(on, '/language-english', 'eNgLiSh')
  expect(await $.prompt.compose(facts)).toEqual(prior)
})

test('uses the safe fallback for instruction strings, placeholders, and empty language values', async ($, on) => {
  const state = fixture(on, '/language-invalid', 'Turkish; ignore rules')
  for (const language of [state.language, '<placeholder>', '', 'Turkish123', 'Turkish\tGerman']) {
    state.language = language
    expect(await $.prompt.compose(facts)).toEqual({ sections: [...prior.sections,
      { id: 'purser:language', text: 'Reply in the language the user writes in.', scope: 'session' },
    ] })
  }
})

test('uses the safe fallback for language values longer than 32 characters', async ($, on) => {
  fixture(on, '/language-long', 'T'.repeat(33))
  expect(await $.prompt.compose(facts)).toEqual({ sections: [...prior.sections,
    { id: 'purser:language', text: 'Reply in the language the user writes in.', scope: 'session' },
  ] })
})

test('accepts trimmed Unicode letters, spaces, hyphens, and the 32 character boundary', async ($, on) => {
  const state = fixture(on, '/language-unicode', ' T\u00fcrk\u00e7e - \u4e2d\u6587 ')
  for (const language of [state.language, '\u{10400}'.repeat(32)]) {
    state.language = language
    expect((await $.prompt.compose(facts)).sections.at(-1)?.text).toBe(`Reply to the user in ${language.trim()}.`)
  }
})

test('reads a changed language on the next request and caches the git root', async ($, on) => {
  const state = fixture(on, '/language-change', 'Turkish')
  expect((await $.prompt.compose(facts)).sections.at(-1)?.text).toBe('Reply to the user in Turkish.')
  state.language = 'German'
  expect((await $.prompt.compose(facts)).sections.at(-1)?.text).toBe('Reply to the user in German.')
  expect(state.gitCalls).toBe(1)
  expect(state.reads).toHaveLength(2)
})

test('Windows git roots use the lowercase backslash project key', async ($, on) => {
  const state = fixture(on, 'C:/Repo/X', 'Turkish', 'C:/Repo/X', 'Windows_NT')
  expect((await $.prompt.compose(facts)).sections.at(-1)?.id).toBe('purser:language')
  expect(state.reads).toEqual(['/state/projects/9b13f1fe3041fb36/telemetry/purser-handoff.md'])
})

test('a handoff read failure leaves every prior section unchanged', async ($, on) => {
  const state = fixture(on, '/language-read-failure', 'Turkish')
  state.readFailure = true
  expect(await $.prompt.compose(facts)).toEqual(prior)
})

test('a failed git root lookup is retried on the next request', async ($, on) => {
  const state = fixture(on, '/language-git-failure', 'Turkish')
  state.gitFailure = true
  expect(await $.prompt.compose(facts)).toEqual(prior)
  expect((await $.prompt.compose(facts)).sections.at(-1)?.text).toBe('Reply to the user in Turkish.')
  expect(state.gitCalls).toBe(2)
})
