import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import test from 'node:test';
import ts from 'typescript';

const source = readFileSync(join(import.meta.dirname, 'quota-routing-status.ts'), 'utf8');
const quotasSource = readFileSync(join(import.meta.dirname, '../../system/data/quotas.ts'), 'utf8');
const quotasJS = ts.transpileModule(quotasSource.replace(/^import[^\n]*\n/gm, ''), {
  compilerOptions: { module: ts.ModuleKind.ESNext, target: ts.ScriptTarget.ES2023 },
}).outputText;
const quotas = await import(`data:text/javascript;base64,${Buffer.from(quotasJS).toString('base64')}`);
globalThis.__routingQuotaParsers = quotas;
const transpiled = ts.transpileModule(
  source
    .replace(/^import type[^\n]*\n/gm, '')
    .replace(/^import[^\n]*\n/gm, 'const { parseQuotaLimits } = globalThis.__routingQuotaParsers;\n'),
  {
  compilerOptions: { module: ts.ModuleKind.ESNext, target: ts.ScriptTarget.ES2023 },
}).outputText;
const { getChannelQuotaRoutingIndicator } = await import(`data:text/javascript;base64,${Buffer.from(transpiled).toString('base64')}`);

const status = (value, quotaData = {}) => ({ status: value, quotaData });
const now = Date.now();
const windowLimit = (ref, usageRatio, extra = {}) => ({
  type: 'token', window: '5h', status: 'available', ready: true, usageRatio,
  periodStart: new Date(now - 3600000).toISOString(), nextResetAt: new Date(now + 3600000).toISOString(),
  ...(ref ? { account_ref: ref, account_status: 'available' } : {}), ...extra,
});
function indicator(limits, overall = 'available', mode = 'BACKPRESSURE', provided = false) {
  const quotaData = { _quota_accounts_version: 1, _limits: limits };
  return getChannelQuotaRoutingIndicator({ providerQuotaStatus: status(overall, quotaData), settings: { quotaRoutingMode: mode } },
    undefined, undefined, provided ? quotas.parseQuotaLimits(quotaData) : undefined);
}

test('#0053: one pressured OAuth account cannot throttle an open alternative (raw and parsed limits)', () => {
  for (const provided of [false, true]) assert.equal(indicator([windowLimit('a', 0.8), windowLimit('b', 0.2)], 'available', 'BACKPRESSURE', provided), undefined);
});

test('#0069: persisted camelCase metadata survives parser and routing for account OR and availability groups', () => {
  const persisted = (ref, ratio, group) => ({ ...windowLimit(undefined, ratio), accountRef: ref,
    accountStatus: 'available', ...(group ? { availabilityGroup: group } : {}) });
  const limits = [persisted('a', 0.8), persisted('b', 0.2)];
  const parsed = quotas.parseQuotaLimits({ _limits: limits });
  assert.deepEqual(parsed.map(({ accountRef, accountStatus }) => ({ accountRef, accountStatus })), [
    { accountRef: 'a', accountStatus: 'available' }, { accountRef: 'b', accountStatus: 'available' },
  ]);
  for (const provided of [false, true]) {
    assert.equal(indicator(limits, 'available', 'BACKPRESSURE', provided), undefined);
    const grouped = [persisted('a', 0.8, 'models'), persisted('a', 0.2, 'models')];
    assert.equal(quotas.parseQuotaLimits({ _limits: grouped })[0].availabilityGroup, 'models');
    assert.equal(indicator(grouped, 'available', 'BACKPRESSURE', provided), undefined);
  }
  assert.equal(quotas.parseQuotaLimits({ _limits: [{ ...limits[0], account_ref: 'legacy' }] })[0].accountRef, 'a', 'public camelCase takes precedence');
});

test('OAuth windows stay ANDed within an account and accounts remain alternatives', () => {
  assert.equal(indicator([windowLimit('a', 0.8), windowLimit('a', 0.2, { window: '7d' })]), 'backpressure');
  assert.equal(indicator([windowLimit('a', 0.8), windowLimit('b', 0.9)]), 'backpressure');
  assert.equal(indicator([windowLimit('a', 0.8), windowLimit('b', 1, { status: 'exhausted', account_status: 'exhausted' })]), 'backpressure');
});

test('Antigravity availability groups preserve open pools inside each account', () => {
  const pool = { availability_group: 'models' };
  assert.equal(indicator([windowLimit('a', 0.8, pool), windowLimit('a', 0.2, { ...pool, window: 'gemini' })]), undefined);
  assert.equal(indicator([windowLimit('a', 0.8, pool), windowLimit('a', 0.9, { ...pool, window: 'gemini' })]), 'backpressure');
});

test('unknown is not an open account; exhausted windows do not contribute pressure; expired and ignored limits stay neutral', () => {
  const unknown = windowLimit('b', 0, { status: 'unknown', account_status: 'unknown', ready: false });
  assert.equal(indicator([windowLimit('a', 0.8), unknown]), 'backpressure');
  assert.equal(indicator([unknown], 'unknown'), undefined);
  assert.equal(indicator([windowLimit('a', 1, { status: 'exhausted', account_status: 'exhausted' }), unknown], 'unknown'), undefined);
  assert.equal(indicator([windowLimit('a', 0.8, { nextResetAt: new Date(now - 1000).toISOString() })]), undefined);
  assert.equal(indicator([windowLimit('a', 0.8)], 'available', 'IGNORE_QUOTA'), undefined);
  // M04 omits disabled accounts from the top-level routing envelope. Their display rows cannot provide open capacity.
  const quotaData = { _limits: [windowLimit('a', 0.8)], _subscriptions: [{ id: 'disabled', disabled: true, quotaData: { _limits: [windowLimit('b', 0.1)] } }] };
  assert.equal(getChannelQuotaRoutingIndicator({ providerQuotaStatus: status('available', quotaData), settings: { quotaRoutingMode: 'BACKPRESSURE' } }), 'backpressure');
});

test('balance-only OAuth observations remain open; only exhausted measured windows use the paid fallback hint', () => {
  const balance = windowLimit('a', 0.1, { window: 'credits' });
  assert.equal(indicator([balance]), undefined);
  assert.equal(indicator([windowLimit('a', 1, { status: 'exhausted' }), balance]), 'backpressure');
  assert.equal(indicator([windowLimit('a', 1, { status: 'exhausted' }), balance, windowLimit('b', 0.1)]), undefined);
});

test('legacy API key payload keeps its existing any-window pressure behavior', () => {
  assert.equal(indicator([windowLimit(undefined, 0.8), windowLimit(undefined, 0.2)]), 'backpressure');
});

test('exhausted status is shown when the backend removes exhausted channels', () => {
  assert.equal(
    getChannelQuotaRoutingIndicator({ providerQuotaStatus: status('exhausted'), settings: { quotaRoutingMode: 'REMOVE_ON_EXHAUSTED' } }),
    'exhausted'
  );
});

test('ignore quota mode does not show a quota routing indicator', () => {
  assert.equal(
    getChannelQuotaRoutingIndicator({ providerQuotaStatus: status('exhausted'), settings: { quotaRoutingMode: 'IGNORE_QUOTA' } }),
    undefined
  );
});

test('a pressured quota window is shown as backpressure for an effective backpressure mode', () => {
  const now = Date.now();
  assert.equal(
    getChannelQuotaRoutingIndicator(
      {
        providerQuotaStatus: status('available', {
          _limits: [{ type: 'token', window: '5h', status: 'available', usageRatio: 0.8, periodStart: new Date(now - 60 * 60 * 1000).toISOString(), nextResetAt: new Date(now + 60 * 60 * 1000).toISOString() }],
        }),
        settings: { quotaRoutingMode: 'INHERIT' },
      },
      'BACKPRESSURE'
    ),
    'backpressure'
  );
});

test('an available quota window without pressure does not show a quota routing indicator', () => {
  const now = Date.now();
  assert.equal(
    getChannelQuotaRoutingIndicator({
      providerQuotaStatus: status('available', {
        _limits: [{ type: 'token', window: '5h', status: 'available', usageRatio: 0.2, periodStart: new Date(now - 60 * 60 * 1000).toISOString(), nextResetAt: new Date(now + 60 * 60 * 1000).toISOString() }],
      }),
      settings: { quotaRoutingMode: 'BACKPRESSURE' },
    }),
    undefined
  );
});

test('a pressured quota window does not show backpressure when the channel removes only on exhaustion', () => {
  const now = Date.now();
  assert.equal(
    getChannelQuotaRoutingIndicator({
      providerQuotaStatus: status('available', {
        _limits: [{ type: 'token', window: '5h', status: 'available', usageRatio: 0.8, periodStart: new Date(now - 60 * 60 * 1000).toISOString(), nextResetAt: new Date(now + 60 * 60 * 1000).toISOString() }],
      }),
      settings: { quotaRoutingMode: 'REMOVE_ON_EXHAUSTED' },
    }),
    undefined
  );
});
