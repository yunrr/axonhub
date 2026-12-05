// 职责: 将个人多订阅追加与移除接入渠道表单，复用统一条目规则。
// 关联文件:
//   frontend/src/features/channels/data/oauth-entries.ts
//   frontend/src/features/channels/components/channels-action-dialog.tsx
//   frontend/src/locales/en.json
//   frontend/src/locales/zh.json
// 注意事项: 授权过程继续由 useOAuthFlow 管理；重复录入不清除旧输入或更改 ID。
import { useCallback } from 'react';
import type { UseFormReturn } from 'react-hook-form';
import { useTranslation } from 'react-i18next';
import { toast } from 'sonner';
import { appendOAuthEntry } from '../data/oauth-entries';
import type { z } from 'zod';
import type { createChannelInputSchema, updateChannelInputSchema } from '../data/schema';

type ChannelFormValues = z.infer<typeof createChannelInputSchema> | z.infer<typeof updateChannelInputSchema>;
type SubscriptionForm = Pick<UseFormReturn<ChannelFormValues>, 'getValues' | 'setValue' | 'clearErrors' | 'watch'>;

export function useOAuthSubscriptions(form: SubscriptionForm) {
  const { t } = useTranslation();
  const appendOAuthSubscription = useCallback((raw: string): boolean => {
    const result = appendOAuthEntry(form.getValues('credentials.oauths'), form.getValues('credentials.apiKey'), raw);
    if (result.status === 'invalid') {
      toast.error(t('channels.dialogs.oauth.errors.credentialsInvalid'));
      return false;
    }
    if (result.status === 'duplicate') {
      toast.info(t('channels.dialogs.oauth.subscriptionDuplicate'));
      return true;
    }
    form.setValue('credentials.oauths', result.entries, { shouldDirty: true, shouldValidate: true });
    if (result.migratedLegacy) form.setValue('credentials.apiKey', undefined, { shouldDirty: true });
    form.clearErrors('credentials.apiKey');
    toast.success(t('channels.dialogs.oauth.subscriptionAdded'));
    return true;
  }, [form, t]);

  const removeOAuthSubscription = useCallback((id: string) => {
    form.setValue('credentials.oauths', (form.getValues('credentials.oauths') ?? []).filter((entry) => entry.id !== id), {
      shouldDirty: true, shouldValidate: true,
    });
  }, [form]);

  return { appendOAuthSubscription, removeOAuthSubscription, oauthSubscriptions: form.watch('credentials.oauths') };
}
