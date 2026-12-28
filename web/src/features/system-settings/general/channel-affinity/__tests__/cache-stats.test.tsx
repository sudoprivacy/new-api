// sudoapi: Keep affinity hints out of URLs and distinguish temporary references.
import { render, screen } from '@testing-library/react'
import { expect, test, vi } from 'vitest'

import { api } from '@/lib/api'

import { CacheStatsDialog } from '../cache-stats-dialog'

vi.mock('@/lib/api', () => ({ api: { get: vi.fn() } }))

function openStats(key_fp: string, key_hint: string) {
  vi.mocked(api.get).mockResolvedValueOnce({
    data: { success: true, data: { key_fp, total: 2, hit: 1 } },
  })
  render(
    <CacheStatsDialog
      open
      onOpenChange={vi.fn()}
      target={{ rule_name: 'example', using_group: 'group', key_hint, key_fp }}
    />
  )
}

test('a temporary reference opens statistics without displaying an identity fingerprint', async () => {
  openStats('req-example', '')
  expect(await screen.findByText('1/2 (50.00%)')).toBeInTheDocument()
  expect(screen.queryByText('Key Fingerprint')).not.toBeInTheDocument()
  expect(screen.queryByText('req-example')).not.toBeInTheDocument()
})

test('a historical row still opens statistics without copying the key hint into the URL', async () => {
  openStats('abcd1234', 'example-hint')
  expect(await screen.findByText('abcd1234')).toBeInTheDocument()
  expect(api.get).toHaveBeenCalledWith(
    '/api/log/channel_affinity_usage_cache',
    expect.objectContaining({
      params: { rule_name: 'example', using_group: 'group', key_fp: 'abcd1234' },
    })
  )
})
