import type { EngineInterface } from 'claude-code'
import { platformBinary } from './read.js'

export type ProjectKeyHost = {
  env: Pick<EngineInterface['env'], 'get'>
  process: Pick<EngineInterface['process'], 'run'>
  plugin: Pick<EngineInterface['plugin'], 'root'>
}

const keys = new Map<string, Promise<string | undefined>>()
const binaryPaths = new Map<string, Promise<string>>()

export async function hookBinary($: ProjectKeyHost): Promise<string> {
  const [os, ostype, arch, hosttype] = await Promise.all([
    $.env.get('OS'), $.env.get('OSTYPE'), $.env.get('PROCESSOR_ARCHITECTURE'), $.env.get('HOSTTYPE'),
  ])
  const cacheKey = `${$.plugin.root}\0${os ?? ''}\0${ostype ?? ''}\0${arch ?? ''}\0${hosttype ?? ''}`
  let binaryPath = binaryPaths.get(cacheKey)
  if (!binaryPath) {
    binaryPath = (async () => {
      let goos = os === 'Windows_NT' ? 'windows' : /darwin/i.test(ostype ?? '') ? 'darwin' : /linux/i.test(ostype ?? '') ? 'linux' : ''
      let goarch = /^(amd64|x86_64)$/i.test(arch ?? hosttype ?? '') ? 'amd64' : /^(arm64|aarch64)$/i.test(arch ?? hosttype ?? '') ? 'arm64' : ''
      if (!goos || !goarch) {
        const uname = await $.process.run(['uname', '-s', '-m'], { timeoutMs: 1000 })
        if (uname.exitCode !== 0) throw new Error('platform detection failed')
        const [system, machine] = uname.stdout.trim().split(/\s+/)
        goos ||= /darwin/i.test(system ?? '') ? 'darwin' : /linux/i.test(system ?? '') ? 'linux' : ''
        goarch ||= /^(amd64|x86_64)$/i.test(machine ?? '') ? 'amd64' : /^(arm64|aarch64)$/i.test(machine ?? '') ? 'arm64' : ''
      }
      if (!goos || !goarch) throw new Error('unsupported platform')
      return `${$.plugin.root}/bin/${platformBinary(goos, goarch)}`
    })().catch(error => { binaryPaths.delete(cacheKey); throw error })
    binaryPaths.set(cacheKey, binaryPath)
  }
  return binaryPath
}

export async function projectKeyForCwd($: ProjectKeyHost, cwd: string): Promise<string | undefined> {
  let key = keys.get(cwd)
  if (!key) {
    key = (async () => {
      const root = await $.process.run(['git', 'rev-parse', '--show-toplevel'], { cwd, timeoutMs: 10_000 })
      if (root.exitCode !== 0) {
        if (/\bnot a git repository\b/i.test(root.stderr)) {
          keys.delete(cwd)
          return undefined
        }
        throw new Error('project root unavailable')
      }
      const repository = root.stdout.trim()
      if (!repository) throw new Error('project root unavailable')
      const result = await $.process.run([await hookBinary($), 'project-key', repository], { cwd, timeoutMs: 1000 })
      const projectKey = result.stdout.trim()
      if (result.exitCode !== 0 || !/^[0-9a-f]{16}$/.test(projectKey)) throw new Error('project key unavailable')
      return projectKey
    })()
    keys.set(cwd, key)
    void key.catch(() => { if (keys.get(cwd) === key) keys.delete(cwd) })
  }
  return key
}
