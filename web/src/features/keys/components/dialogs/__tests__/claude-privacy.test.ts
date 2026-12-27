// sudoapi: Claude Code privacy settings and local verification.
import { spawnSync } from 'node:child_process'
import { mkdtempSync, rmSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'

import { expect, it } from 'vitest'

import {
  addPrivacyConfig,
  localCheck,
  privacySettings,
  type PrivacyMode,
} from '../claude-privacy'

function check(
  mode: PrivacyMode,
  settings: string,
  env: Record<string, string> = {}
) {
  const dir = mkdtempSync(join(tmpdir(), 'cc-settings-'))
  try {
    writeFileSync(join(dir, 'settings.json'), settings)
    return spawnSync(process.execPath, ['--input-type=module', '-'], {
      input: localCheck(mode),
      encoding: 'utf8',
      env: { CLAUDE_CONFIG_DIR: dir, ...env },
    })
  } finally {
    rmSync(dir, { recursive: true })
  }
}

it('keeps auto-update available in light and detects a missing strict option', () => {
  const light = privacySettings('light')
  expect(light.env).toEqual({
    DISABLE_TELEMETRY: '1',
    DISABLE_ERROR_REPORTING: '1',
    CLAUDE_CODE_ENABLE_TELEMETRY: '0',
    CLAUDE_CODE_DISABLE_FEEDBACK_SURVEY: '1',
  })
  expect(check('light', JSON.stringify(light)).status).toBe(0)
  expect(check('strict', JSON.stringify(light)).status).toBe(1)
  expect(
    check('strict', JSON.stringify(privacySettings('strict'))).status
  ).toBe(0)
})
it('reports conflicting values and invalid files without printing their contents', () => {
  const result = check('light', JSON.stringify(privacySettings('light')), {
    DISABLE_TELEMETRY: 'private-value',
  })
  expect(result.status).toBe(1)
  expect(result.stdout).toContain('DISABLE_TELEMETRY CHECK')
  expect(result.stdout).not.toContain('private-value')
  const invalid = check('strict', 'private-content')
  expect(invalid.status).toBe(2)
  expect(invalid.stderr).not.toContain('private-content')
})

it('carries exactly the selected privacy settings in Claude imports only', () => {
  for (const mode of ['light', 'strict'] as const) {
    const link = new URLSearchParams({ apiKey: 'fake-key', model: 'example' })
    addPrivacyConfig(link, 'claude', mode)
    const parsed = new URLSearchParams(link.toString())
    expect(parsed.get('configFormat')).toBe('json')
    expect(JSON.parse(atob(parsed.get('config') ?? ''))).toEqual(
      privacySettings(mode)
    )
    expect(parsed.get('apiKey')).toBe('fake-key')
    const other = new URLSearchParams()
    addPrivacyConfig(other, 'codex', mode)
    expect(other.size).toBe(0)
  }
})
