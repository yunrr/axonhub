// 职责: 呈现个人 OAuth 订阅列表及移除操作，不复制供应商授权表单。
// 关联文件:
//   frontend/src/features/channels/components/channels-action-dialog.tsx
//   frontend/src/features/channels/hooks/use-oauth-subscriptions.ts
//   frontend/src/locales/en.json
//   frontend/src/locales/zh.json
import { X } from 'lucide-react';
import { useTranslation } from 'react-i18next';
import { Badge } from '@/components/ui/badge';
import type { NamedOAuthCredentials } from '../data/schema';

export function OAuthSubscriptionList({ entries, onRemove, disabled }: {
  entries?: NamedOAuthCredentials[] | null;
  onRemove: (id: string) => void;
  disabled?: boolean;
}) {
  const { t } = useTranslation();
  if (!entries?.length) return null;
  return (
    <div className='mt-3 space-y-1.5'>
      <p className='text-sm font-medium'>{t('channels.dialogs.oauth.subscriptionsTitle', { count: entries.length })}</p>
      <div className='flex flex-wrap gap-1.5'>
        {entries.map((entry) => (
          <Badge key={entry.id} variant='secondary' className='gap-1 pr-1'>
            <span className='max-w-48 truncate'>{entry.name || `${entry.id}…`.slice(0, 16)}</span>
            <button
              type='button'
              aria-label={t('common.buttons.delete')}
              disabled={disabled}
              className='hover:bg-muted rounded-full p-0.5'
              onClick={() => onRemove(entry.id)}
            >
              <X className='h-3 w-3' />
            </button>
          </Badge>
        ))}
      </div>
      <p className='text-muted-foreground text-xs'>{t('channels.dialogs.oauth.subscriptionsHint')}</p>
    </div>
  );
}
