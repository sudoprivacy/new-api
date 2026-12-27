// sudoapi: Claude Code privacy settings and local verification.
import { useTranslation } from 'react-i18next'
import { toast } from 'sonner'

import { Button } from '@/components/ui/button'
import { copyToClipboard } from '@/lib/copy-to-clipboard'

import { localCheck, privacySettings, type PrivacyMode } from './claude-privacy'

export function ClaudePrivacyPanel({
  mode,
  onChange,
}: {
  mode: PrivacyMode
  onChange: (mode: PrivacyMode) => void
}) {
  const { t } = useTranslation()
  const config = JSON.stringify(privacySettings(mode), null, 2)

  async function copy() {
    if (await copyToClipboard(config)) {
      toast.success(t('Privacy settings copied'))
    } else toast.error(t('Copy failed'))
  }

  return (
    <details className='rounded-lg border p-3 text-sm'>
      <summary className='cursor-pointer font-medium'>
        {t('Claude Code privacy')} ·{' '}
        {mode === 'light' ? t('Light') : t('Strict')}
      </summary>
      <div className='mt-3 space-y-3'>
        <div className='flex gap-2'>
          {(['light', 'strict'] as const).map((item) => (
            <Button
              key={item}
              type='button'
              size='sm'
              aria-pressed={item === mode}
              variant={item === mode ? 'default' : 'outline'}
              onClick={() => onChange(item)}
            >
              {item === 'light' ? t('Light') : t('Strict')}
            </Button>
          ))}
        </div>
        <p>
          {t('Disable analytics, error reports, telemetry export and surveys.')}
        </p>
        {mode === 'strict' && (
          <p role='status' className='text-amber-700 dark:text-amber-300'>
            {t(
              'Strict also disables automatic updates. Update Claude Code manually.'
            )}
          </p>
        )}
        <p className='text-muted-foreground'>
          {t(
            'Confirm the import in CC Switch and restart Claude Code. If your version ignores env, merge it into ~/.claude/settings.json on the machine running Claude Code.'
          )}
        </p>
        <pre className='bg-muted overflow-x-auto rounded-md p-2 text-xs'>
          {config}
        </pre>
        <Button type='button' size='sm' variant='outline' onClick={copy}>
          {t('Copy privacy settings')}
        </Button>
        <div className='border-t pt-2'>
          <a
            className='underline'
            download='check-claude.mjs'
            href={`data:text/javascript;charset=utf-8,${encodeURIComponent(
              localCheck(mode)
            )}`}
          >
            {t('Download read-only settings check')}
          </a>
          <p className='text-muted-foreground mt-1 text-xs'>
            {t(
              'Review the file and run it locally with Node.js 18+. Checks user settings and shell conflicts only. No uploads or traffic inspection.'
            )}
          </p>
          <code className='text-xs'>node check-claude.mjs</code>
        </div>
      </div>
    </details>
  )
}
