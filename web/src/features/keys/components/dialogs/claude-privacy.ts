// sudoapi: Claude Code privacy settings and local verification.
export type PrivacyMode = 'light' | 'strict'

export function privacySettings(mode: PrivacyMode) {
  const env: Record<string, string> = {
    DISABLE_TELEMETRY: '1',
    DISABLE_ERROR_REPORTING: '1',
    CLAUDE_CODE_ENABLE_TELEMETRY: '0',
    CLAUDE_CODE_DISABLE_FEEDBACK_SURVEY: '1',
  }
  if (mode === 'strict') env.CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC = '1'
  return { env }
}

// The file is generated from constants. No key, browser state, URL or form data.
export function localCheck(mode: PrivacyMode) {
  return `// Read-only check for Claude Code user settings. Requires Node.js 18+.
import { readFileSync, lstatSync } from 'node:fs'
import { join } from 'node:path'
import { homedir } from 'node:os'
const expected = ${JSON.stringify(privacySettings(mode).env, null, 2)}
const file = join(process.env.CLAUDE_CONFIG_DIR || join(homedir(), '.claude'), 'settings.json')
try {
  const info = lstatSync(file)
  if (!info.isFile() || info.size > 1048576) throw Error()
  const settings = JSON.parse(readFileSync(file, 'utf8').replace(/^\\uFEFF/, ''))
  for (const [name, value] of Object.entries(expected)) {
    const matches = settings?.env?.[name] === value &&
      (process.env[name] === undefined || process.env[name] === value)
    console.log(name, matches ? 'OK' : 'CHECK')
    if (!matches) process.exitCode = 1
  }
  console.log('User settings and shell conflicts only. Other overrides and network traffic are unverified.')
} catch {
  console.error('Cannot verify local settings.json')
  process.exitCode = 2
}
`
}

// CC Switch reads the inline JSON env and merges its provider fields separately.
// Only ASCII policy constants are encoded here. Never duplicate a key in config.
export function addPrivacyConfig(
  params: URLSearchParams,
  app: string,
  mode: PrivacyMode
) {
  if (app !== 'claude') return
  params.set('configFormat', 'json')
  params.set('config', btoa(JSON.stringify(privacySettings(mode))))
}
