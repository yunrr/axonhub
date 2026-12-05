// 职责: 折叠展示个人订阅额度行，复用调用者的供应商 QuotaRow。
// 关联文件:
//   frontend/src/components/quota-badges.tsx
//   frontend/src/features/system/data/quotas.ts
//   frontend/src/locales/en.json
//   frontend/src/locales/zh.json
// 注意事项:
//   展开后才挂载子行，不建立第二个滚动容器或复制供应商分支。
import { useId, useState, type ReactNode } from 'react';
import { ChevronDown, ChevronRight } from 'lucide-react';
import { useTranslation } from 'react-i18next';
import type { ProviderQuotaChannel } from '@/features/system/data/quotas';

export function QuotaSubscriptions({ subscriptions, renderRow }: {
  subscriptions?: ProviderQuotaChannel[];
  renderRow: (subscription: ProviderQuotaChannel) => ReactNode;
}) {
  const { t } = useTranslation();
  const [expanded, setExpanded] = useState(false);
  const contentID = useId();
  if (!subscriptions?.length) return null;
  return (
    <div className='ml-6 mt-3 min-w-0'>
      <button type='button'
        className='text-muted-foreground hover:text-foreground flex items-center gap-1.5 text-xs font-medium transition-colors'
        onClick={() => setExpanded((value) => !value)} aria-expanded={expanded} aria-controls={contentID}
        title={t('quota.label.toggle_subscriptions')}>
        {expanded ? <ChevronDown className='h-3.5 w-3.5' /> : <ChevronRight className='h-3.5 w-3.5' />}
        {t('quota.label.subscription_count', { count: subscriptions.length })}
      </button>
      {expanded && <div id={contentID} className='border-border/60 mt-2 min-w-0 border-l pl-3'>
        {subscriptions.map(renderRow)}
      </div>}
    </div>
  );
}
