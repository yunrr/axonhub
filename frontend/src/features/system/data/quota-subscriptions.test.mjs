// Exercise the real compatibility adapter and provider parser; framework query state is synthetic.
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import test from 'node:test';
import ts from 'typescript';
const compile = (source) => ts.transpileModule(source, { compilerOptions: { module: ts.ModuleKind.ESNext, target: ts.ScriptTarget.ES2023 } }).outputText;
const load = (source) => import(`data:text/javascript;base64,${Buffer.from(compile(source)).toString('base64')}`);
const helper = await load(readFileSync(new URL('./quota-subscriptions.ts', import.meta.url), 'utf8').replace(/^import[^\n]*\n/gm, ''));
let data;
globalThis.__quotaSubscriptionBindings = { ...helper, useMemo: fn => fn(), useQuery: () => ({ data, isLoading: false, isError: false }) };
const quotas = await load('const { parseQuotaSubscriptions, useMemo, useQuery } = globalThis.__quotaSubscriptionBindings;\n' +
  readFileSync(new URL('./quotas.ts', import.meta.url), 'utf8').replace(/^import[^\n]*\n/gm, ''));
function parse(type, payload) {
  data = { queryChannels: { edges: [{ node: { id: 'real-channel', name: 'Channel', type, settings: null, orderingWeight: 1, disabledAPIKeys: [],
    providerQuotaStatus: { status: 'available', ready: true, nextResetAt: null, providerType: type, quotaData: payload } } }] } };
  return quotas.useProviderQuotaStatuses().channels[0];
}
const row = (id, quotaData = {}) => ({ id, name: `Name ${id}`, status: 'available', ready: true, quotaData });

test('new account observations preserve disabled ownership/ref without replacing any identity', () => {
  const channel = parse('codex', { _quota_accounts_version: 1, _subscriptions: [
    { ...row('a'), ref: 'public-a', disabled: true, quotaDisabled: false },
    { ...row('b'), ref: 'public-b', disabled: true, quotaDisabled: true },
  ] });
  assert.equal(channel.subscriptionID, undefined);
  assert.deepEqual(channel.subscriptions.map(({ id, channelID, subscriptionID, accountRef, disabled, quotaDisabled }) =>
    ({ id, channelID, subscriptionID, accountRef, disabled, quotaDisabled })), [
    { id: 'real-channel:a', channelID: 'real-channel', subscriptionID: 'a', accountRef: 'public-a', disabled: true, quotaDisabled: false },
    { id: 'real-channel:b', channelID: 'real-channel', subscriptionID: 'b', accountRef: 'public-b', disabled: true, quotaDisabled: true },
  ]);
  assert.equal(helper.getSubscriptionResetQuota(channel), undefined);
  assert.equal(helper.getSubscriptionResetQuota(channel, 'missing'), undefined);
  assert.equal(helper.getSubscriptionResetQuota(channel, 'b'), channel.subscriptions[1]);
});

test('legacy single and multiple subscriptions retain provider-specific data and exact reset targets', () => {
  for (const type of ['codex', 'claudecode', 'xai_subscription', 'github_copilot', 'antigravity']) {
    const payload = { providerFixture: type, _resets: { supported: true, resets: [{ id: `${type}-credit` }] } };
    for (const ids of [['single'], ['a', 'b']]) {
      const channel = parse(type, { _subscriptions: ids.map(id => row(id, payload)) });
      assert.equal(channel.type, type);
      assert.equal(channel.subscriptionID, ids.length === 1 ? 'single' : undefined);
      assert.deepEqual(channel.subscriptions.map(entry => entry.quotaStatus.quotaData._resets.resets[0].id), ids.map(() => `${type}-credit`));
      assert.equal(channel.subscriptions.every(entry => entry.type === type && entry.channelID === 'real-channel'), true);
      assert.equal(helper.getSubscriptionResetQuota(channel)?.subscriptionID, ids.length === 1 ? 'single' : undefined);
    }
  }
});

test('malformed neighbors cannot erase a valid legacy subscription; absent snapshots keep the original provider view', () => {
  for (const payload of [null, {}, { _subscriptions: null }, { _subscriptions: [] }]) assert.equal(parse('codex', payload).subscriptions, undefined);
  const channel = parse('codex', { _subscriptions: [null, 3, { id: 'bad', quotaData: [] }, row('good')] });
  assert.deepEqual(channel.subscriptions.map(entry => entry.subscriptionID), ['good']);
  assert.equal(channel.subscriptionID, 'good');
});

test('new normalized envelope fields survive the production parser without inventing fields in old payloads', () => {
  const base = { type: 'token', window: '5h', status: 'available', usageRatio: 0.4, ready: true };
  const [old, current] = quotas.parseQuotaLimits({ _limits: [base, { ...base, account_ref: 'public', account_status: 'warning', availability_group: 'models' }] });
  assert.equal('accountRef' in old, false);
  assert.deepEqual([current.accountRef, current.accountStatus, current.availabilityGroup], ['public', 'warning', 'models']);
});

test('reset credit compatibility retains no-expiry grants, filters lapsed/invalid grants and permits metadata retry', () => {
  const channel = parse('codex', { _subscriptions: [row('single', { _resets: { supported: true, resets: [
    { id: 'expired', expiresAt: '2000-01-01' }, { id: 'invalid', expiresAt: 'bad' }, { id: 'legacy' }, { id: 'current', expiresAt: '2099-01-01' },
  ] } })] });
  assert.deepEqual(helper.getSubscriptionResetQuota(channel).quotaStatus.quotaData._resets.resets.filter(helper.isSubscriptionResetCreditCurrent).map(entry => entry.id), ['legacy', 'current']);
  assert.equal(helper.canAttemptSubscriptionReset(channel), true);
  channel.subscriptions[0].quotaStatus.quotaData._resets = { supported: true, resets: [], error: 'temporary' };
  assert.equal(helper.canAttemptSubscriptionReset(channel), true);
});
