// 职责: 将已有额度观察转换为渠道列表和额度行的提示徽标。
// 关联文件:
//   frontend/src/features/system/data/quotas.ts
//   frontend/src/components/quota-badges.tsx
// 注意事项:
//   提示不参与真实服务路由；仅带账户边界的新 OAuth 载荷按账户比较压力。
import type { QuotaRoutingMode } from '@/features/system/data/system';
import { parseQuotaLimits } from '@/features/system/data/quotas';
import type { Channel } from '../data/schema';

export type ChannelQuotaRoutingIndicator = 'exhausted' | 'backpressure';
type QuotaLimit = {
  window?: string; status: string; usageRatio: number; periodStart?: string | null; nextResetAt?: string | null;
  accountRef?: string; accountStatus?: string; availabilityGroup?: string;
};

export function getChannelQuotaRoutingIndicator(
  channel: Pick<Channel, 'providerQuotaStatus' | 'settings'> & { quotaRoutingMode?: QuotaRoutingMode | null },
  globalDefaultMode?: QuotaRoutingMode,
  effectiveModeOverride?: QuotaRoutingMode | null,
  limits?: readonly QuotaLimit[],
  statusOverride?: string
): ChannelQuotaRoutingIndicator | undefined {
  const channelMode = channel.settings?.quotaRoutingMode ?? channel.quotaRoutingMode;
  const effectiveMode = effectiveModeOverride ?? (channelMode && channelMode !== 'INHERIT' ? channelMode : globalDefaultMode);
  if (effectiveMode === 'IGNORE_QUOTA') return undefined;

  if ((statusOverride ?? channel.providerQuotaStatus?.status) === 'exhausted') return 'exhausted';

  if (effectiveMode === 'BACKPRESSURE' && hasQuotaWindowPressure(channel.providerQuotaStatus?.quotaData, limits)) {
    return 'backpressure';
  }

  return undefined;
}

function hasQuotaWindowPressure(quotaData: unknown, providedLimits?: readonly QuotaLimit[]): boolean {
  const now = Date.now();
  const limits = providedLimits ?? parseQuotaLimits(quotaData);
  const accounts = new Map<string, QuotaLimit[]>();
  for (const limit of limits) {
    if (limit.accountRef) accounts.set(limit.accountRef, [...(accounts.get(limit.accountRef) ?? []), limit]);
  }
  // Old API key snapshots keep their original hint. M04 omits disabled OAuth
  // accounts from the top-level limits; display-only subscriptions are not capacity.
  if (accounts.size === 0) return limits.some((limit) => isQuotaWindowAhead(limit, now));
  let pressured = false;
  for (const account of accounts.values()) {
    if (account[0].accountStatus === 'exhausted' || account.every((limit) => limit.status === 'unknown')) continue;
    const groups = new Map<string, QuotaLimit[]>();
    for (const limit of account) {
      const key = limit.availabilityGroup ? `group:${limit.availabilityGroup}` : isBalance(limit) ? 'balance' : 'windows';
      groups.set(key, [...(groups.get(key) ?? []), limit]);
    }
    const available = [...groups.values()].some((group) => group[0].availabilityGroup
      ? group.some((limit) => !isExhausted(limit)) : group.every((limit) => !isExhausted(limit)));
    if (!available) continue;
    const windows = account.filter((limit) => !isBalance(limit));
    const balanceFallback = windows.length > 0 && windows.every(isExhausted) && account.some((limit) => isBalance(limit) && !isExhausted(limit));
    const ahead = balanceFallback || [...groups.values()].some((group) => group[0].availabilityGroup
      ? group.some((limit) => isQuotaWindowAhead(limit, now)) && !group.some((limit) => !isBalance(limit) && !isExhausted(limit) && !isQuotaWindowAhead(limit, now))
      : group.some((limit) => isQuotaWindowAhead(limit, now)));
    if (!ahead) return false;
    pressured = true;
  }
  return pressured;
}

const isBalance = (limit: QuotaLimit) => limit.window === 'pay_as_you_go' || limit.window === 'credits';
const isExhausted = (limit: QuotaLimit) => limit.status === 'exhausted' || limit.usageRatio >= 1;

function isQuotaWindowAhead(limit: QuotaLimit, now: number): boolean {
  if (isBalance(limit) || isExhausted(limit) || !limit.periodStart || !limit.nextResetAt) return false;
  const periodStart = Date.parse(limit.periodStart);
  const nextResetAt = Date.parse(limit.nextResetAt);
  if (!Number.isFinite(periodStart) || !Number.isFinite(nextResetAt) || periodStart >= now || nextResetAt <= now || nextResetAt <= periodStart) return false;
  return limit.usageRatio > (now - periodStart) / (nextResetAt - periodStart);
}
