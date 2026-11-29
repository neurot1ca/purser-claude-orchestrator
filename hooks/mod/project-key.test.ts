import { expect, test } from 'claude-code/testing'
import { projectKeyForCwd } from './project-key.js'

test('uses Go canonical project keys and caches them per cwd across platform aliases', async () => {
  const cases = [
    { cwd: 'C:/Repo', os: 'Windows_NT', arch: 'AMD64', root: 'C:\\Repo', key: '1111111111111111', binary: 'purser-hook-windows-amd64.exe' },
    { cwd: 'C:/work/junction', os: 'Windows_NT', arch: 'AMD64', root: 'C:\\Work\\Junction', key: '1111111111111111', binary: 'purser-hook-windows-amd64.exe' },
    { cwd: 'C:/extended', os: 'Windows_NT', arch: 'AMD64', root: '\\\\?\\C:\\Repo', key: '1111111111111111', binary: 'purser-hook-windows-amd64.exe' },
    { cwd: '/var/tmp/repo', os: '', uname: 'Darwin arm64', root: '/var/tmp/repo', key: '2222222222222222', binary: 'purser-hook-darwin-arm64' },
    { cwd: '/private/var/tmp/repo', os: '', uname: 'Darwin arm64', root: '/private/var/tmp/repo', key: '2222222222222222', binary: 'purser-hook-darwin-arm64' },
    { cwd: '/private/VAR/tmp/repo', os: '', uname: 'Darwin arm64', root: '/private/VAR/tmp/repo', key: '2222222222222222', binary: 'purser-hook-darwin-arm64' },
    { cwd: '/home-link/project', os: 'Linux', ostype: 'linux-gnu', hosttype: 'aarch64', root: '/home-link/project', key: '3333333333333333', binary: 'purser-hook-linux-arm64' },
    { cwd: '/home/project', os: 'Linux', ostype: 'linux-gnu', hosttype: 'aarch64', root: '/home/project', key: '3333333333333333', binary: 'purser-hook-linux-arm64' },
  ]
  for (const item of cases) {
    const calls: (readonly string[])[] = []
    const api = {
      plugin: { root: '/plugin' },
      env: { get: async (name: string) => ({ OS: item.os, OSTYPE: item.ostype, PROCESSOR_ARCHITECTURE: item.arch, HOSTTYPE: item.hosttype }[name]) },
      process: { run: async (argv: readonly string[]) => {
        calls.push(argv)
        if (argv[0] === 'git') return { isStdoutTruncated: false, isStderrTruncated: false, exitCode: 0, stdout: `${item.root}\n`, stderr: '' }
        if (argv[0] === 'uname') return { isStdoutTruncated: false, isStderrTruncated: false, exitCode: 0, stdout: item.uname ?? '', stderr: '' }
        return { isStdoutTruncated: false, isStderrTruncated: false, exitCode: 0, stdout: `${item.key}\n`, stderr: '' }
      } },
    }
    expect(await projectKeyForCwd(api, item.cwd)).toBe(item.key)
    expect(await projectKeyForCwd(api, item.cwd)).toBe(item.key)
    expect(calls.filter(argv => argv[0] === 'git')).toHaveLength(1)
    expect(calls.filter(argv => argv[1] === 'project-key')).toEqual([[
      `/plugin/bin/${item.binary}`,
      'project-key', item.root,
    ]])
  }
})
