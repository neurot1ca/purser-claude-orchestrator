import type { EngineInterface, On } from 'claude-code'
import { projectKeyForCwd } from './project-key.js'
import { stateRoot } from './state-root.js'

export function registerLanguage(on: On) {
  on('prompt.compose', async ($, e, next) => {
    const prior = await next(e)
    try {
      const cwd = await $.session.cwd()
      const key = await projectKeyForCwd($, cwd)
      if (!key) return prior
      const os = await $.env.get('OS')
      const [purserState, claudeConfig, home] = await Promise.all([
        $.env.get('PURSER_STATE_DIR'),
        $.env.get('CLAUDE_CONFIG_DIR'),
        os === 'Windows_NT' ? $.env.get('USERPROFILE') : $.env.get('HOME'),
      ])
      const runtime = stateRoot({ purserState, claudeConfig, home })
      if (!runtime) return prior
      const handoff = await $.fs.read(`${runtime}/projects/${key}/telemetry/purser-handoff.md`)
      const match = /^[ \t]*User language:[ \t]*([^\r\n]*)/im.exec(handoff)
      if (!match) return prior
      const language = match[1]!.trim()
      if (language.toLowerCase() === 'english') return prior
      const text = !language || language.startsWith('<')
        ? 'Reply in the language the user writes in.'
        : `Reply to the user in ${language}.`
      return { ...prior, sections: [...prior.sections, { id: 'purser:language', text, scope: 'session' }] }
    } catch {
      return prior
    }
  })
}
