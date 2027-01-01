// Execute the production parser, quota hook, QuotaRow handlers and GraphQL reset
// adapter. Only framework scheduling, UI primitives and transport are isolated.
import assert from 'node:assert/strict';
import test from 'node:test';
import { readFileSync } from 'node:fs';
import React from 'react';
import { MutationObserver, QueryClient } from '@tanstack/react-query';
import ts from 'typescript';

let serial = 0;
async function loadProduction(relative, bindings, extra = '') {
  const source = readFileSync(new URL(relative, import.meta.url), 'utf8');
  const ast = ts.createSourceFile(relative, source, ts.ScriptTarget.Latest, true, ts.ScriptKind.TSX);
  const imports = ast.statements.filter(ts.isImportDeclaration).flatMap((node) => {
    const clause = node.importClause;
    if (!clause || clause.isTypeOnly) return [];
    return [clause.name?.text, ...(clause.namedBindings && ts.isNamedImports(clause.namedBindings)
      ? clause.namedBindings.elements.filter((part) => !part.isTypeOnly).map((part) => part.name.text) : [])].filter(Boolean);
  });
  const key = `__quotaTarget${serial++}`;
  globalThis[key] = { React, ...bindings };
  const module = `const { React, ${imports.join(', ')} } = globalThis.${key};\n` +
    ast.statements.filter((node) => !ts.isImportDeclaration(node)).map((node) => node.getText(ast)).join('\n') + extra;
  const { outputText } = ts.transpileModule(module, { compilerOptions: {
    jsx: ts.JsxEmit.React, target: ts.ScriptTarget.ES2023, module: ts.ModuleKind.ESNext,
  } });
  return import(`data:text/javascript;base64,${Buffer.from(outputText).toString('base64')}`);
}

const future = '2099-01-01T00:00:00Z';
const credit = (id) => ({ id, title: id, status: 'held', expiresAt: future, remaining: 1, redeemable: true });
function fixture(ids, type) {
  return { id: 'real-channel', name: 'Channel', type, orderingWeight: 1, settings: null, disabledAPIKeys: [],
    providerQuotaStatus: { status: 'warning', ready: true, nextResetAt: null, providerType: type, quotaData: {
      _resets: { supported: true, eligible: true, resets: [credit('aggregate-credit')] },
      _subscriptions: ids.map((id) => ({ id, name: `Name ${id}`, status: 'warning', ready: true,
        quotaData: { _resets: { supported: true, eligible: true, resets: [credit(`${id}-one`), credit(`${id}-two`)] } } })),
    } } };
}

async function harness(ids, type = 'codex') {
  const calls = [], notices = [], invalidations = [];
  let queryOptions;
  const data = { queryChannels: { edges: [{ node: fixture(ids, type) }] } };
  const waiting = [];
  const queryClient = new QueryClient();
  queryClient.invalidateQueries = async (value) => { invalidations.push(value); };
  let pending = false, refreshFailure = false;
  const subscriptions = await loadProduction('../features/system/data/quota-subscriptions.ts', {});
  const mistral = await loadProduction('../features/system/data/mistral-quota.ts', {});
  const quotas = await loadProduction('../features/system/data/quotas.ts', {
    ...subscriptions, useMemo: (fn) => fn(),
    useQuery: (options) => { queryOptions = options; return { data, isLoading: false, isError: false }; },
    graphqlRequest: async (document, variables) => {
      calls.push({ document, variables });
      if (document.includes('CheckProviderQuotas') && refreshFailure) throw new Error('synthetic refresh failure');
      if (document.includes('ResetChannelQuotaNow') && pending) await new Promise((ok, fail) => { waiting.push({ ok, fail }); });
      return document.includes('ProviderQuotaStatuses') ? data : {};
    },
  });
  const channel = quotas.useProviderQuotaStatuses().channels[0];
  await queryOptions.queryFn();
  assert.ok(calls[0].document.includes('ProviderQuotaStatuses'));
  calls.length = 0;

  const rowStates = [], creditStates = [];
  let states = rowStates, cursor = 0;
  const useState = (initial) => {
    const index = cursor++, store = states;
    if (!(index in store)) store[index] = initial;
    return [store[index], (value) => { store[index] = typeof value === 'function' ? value(store[index]) : value; }];
  };
  const useRef = (initial) => {
    const index = cursor++;
    if (!(index in states)) states[index] = { current: initial };
    return states[index];
  };
  const primitive = ({ children }) => React.createElement('span', null, children);
  const ui = new Proxy({}, { get: () => primitive });
  const bindings = { ...quotas, ...subscriptions, ...mistral, useState, useRef, useMemo: (fn) => fn(), useEffect() {}, useId: () => 'fixture',
    useTranslation: () => ({ t: (key) => key, i18n: { language: 'en' } }),
    useQueryClient: () => queryClient,
    useIsMutating: (filters) => queryClient.isMutating(filters),
    useMutation: (options) => ({ mutateAsync: (variables) => new MutationObserver(queryClient, options).mutate(variables) }),
    toast: { success: (value) => notices.push(['success', value]), error: (value) => notices.push(['error', value]) },
    getChannelQuotaRoutingIndicator: () => null,
  };
  const resetHook = await loadProduction('./use-quota-reset.ts', bindings);
  bindings.useQuotaReset = resetHook.useQuotaReset;
  const subscriptionView = await loadProduction('./quota-subscriptions.tsx', { ...bindings, ChevronDown: primitive, ChevronRight: primitive });
  bindings.QuotaSubscriptions = subscriptionView.QuotaSubscriptions;
  const allBindings = new Proxy(bindings, { get: (target, key) => key in target ? target[key] : ui[key] });
  // Object destructuring in the compiled module reads the proxy's imported names.
  const source = readFileSync(new URL('./quota-badges.tsx', import.meta.url), 'utf8');
  const ast = ts.createSourceFile('quota-badges.tsx', source, ts.ScriptTarget.Latest, true, ts.ScriptKind.TSX);
  for (const statement of ast.statements.filter(ts.isImportDeclaration)) {
    for (const entry of statement.importClause?.namedBindings?.elements ?? []) {
      if (!entry.isTypeOnly && !(entry.name.text in bindings)) bindings[entry.name.text] = allBindings[entry.name.text];
    }
  }
  const claude = await loadProduction('./claude-reset-credits.tsx', bindings);
  bindings.ClaudeResetCredits = claude.ClaudeResetCredits;
  const rows = await loadProduction('./quota-badges.tsx', bindings, '\nexport { QuotaRow };');
  return { channel, calls, notices, invalidations,
    render(row = channel, isSubscription = false, canWrite = false) { states = rowStates; cursor = 0; return rows.QuotaRow({ channel: row, effectiveMode: null, isSubscription, canWrite }); },
    renderCredits(row = channel, isSubscription = false) {
      const component = elements(this.render(row, isSubscription), (el) => el.type === claude.ClaudeResetCredits)[0];
      if (!component) return undefined;
      states = creditStates; cursor = 0;
      return claude.ClaudeResetCredits(component.props);
    },
    defer() { pending = true; },
    release() { pending = false; waiting.splice(0).forEach(({ ok }) => ok()); },
    reject() { pending = false; waiting.splice(0).forEach(({ fail }) => fail(new Error('synthetic failure'))); },
    failRefresh() { refreshFailure = true; },
    renderHook(row = channel, instance = rowStates) { states = instance; cursor = 0; return resetHook.useQuotaReset(row); },
    queryClient,
    renderSubscriptions(props) { states = rowStates; cursor = 0; return subscriptionView.QuotaSubscriptions(props); },
  };
}

function elements(tree, predicate) {
  if (!React.isValidElement(tree)) return Array.isArray(tree) ? tree.flatMap((child) => elements(child, predicate)) : [];
  return [...(predicate(tree) ? [tree] : []), ...React.Children.toArray(tree.props.children).flatMap((child) => elements(child, predicate))];
}
const button = (tree, text) => elements(tree, (el) => !!el.props.onClick && React.Children.toArray(el.props.children).includes(text));
const selectors = (tree) => elements(tree, (el) => typeof el.props.onValueChange === 'function');
const flush = () => new Promise((resolve) => setImmediate(resolve));

test('subscription component mounts rows only after expansion and preserves native keyboard button semantics', async () => {
  const h = await harness(['first', 'second']);
  const mounted = [];
  const props = { subscriptions: h.channel.subscriptions, renderRow: (row) => { mounted.push(row.subscriptionID); return row.name; } };
  let tree = h.renderSubscriptions(props);
  assert.deepEqual(mounted, []);
  const toggle = elements(tree, el => el.type === 'button')[0];
  assert.equal(toggle.props.type, 'button');
  assert.equal(toggle.props['aria-expanded'], false);
  assert.ok(toggle.props['aria-controls']);
  toggle.props.onClick();
  tree = h.renderSubscriptions(props);
  assert.deepEqual(mounted, ['first', 'second']);
  assert.equal(elements(tree, el => el.type === 'button')[0].props['aria-expanded'], true);
  assert.equal(h.renderSubscriptions({ ...props, subscriptions: [] }), null);
});

test('subscription rows show the disable reason alongside quota status without channel pause controls', async () => {
  const h = await harness(['first']);
  const [subscription] = h.channel.subscriptions;
  const disableLabels = ['quota.label.quota_disabled', 'quota.label.account_disabled'];
  for (const [disabled, quotaDisabled, expectedLabel] of [
    [true, true, disableLabels[0]],
    [true, false, disableLabels[1]],
    [false, false, undefined],
  ]) {
    const tree = h.render({ ...subscription, disabled, quotaDisabled, routingPaused: true }, true);
    const labels = elements(tree, (el) => typeof el.props.children === 'string').map((el) => el.props.children);
    assert.ok(labels.includes('quota.status.warning'));
    assert.ok(!labels.includes('quota.status.paused'));
    assert.equal(elements(tree, (el) => el.type.name === 'QuotaPauseButton').length, 0);
    assert.deepEqual(labels.filter((label) => disableLabels.includes(label)), expectedLabel ? [expectedLabel] : []);
  }

  const channel = { ...h.channel, routingPaused: true };
  for (const canWrite of [false, true]) {
    const tree = h.render(channel, false, canWrite);
    assert.equal(elements(tree, (el) => el.props.children === 'quota.status.paused').length, 1);
    assert.equal(elements(tree, (el) => el.type.name === 'QuotaPauseButton').length, canWrite ? 1 : 0);
  }
});

test('unknown reset account sends no mutation and failed requests retry once with one toast per outcome', async () => {
  const h = await harness(['first', 'second']);
  await h.renderHook().handleResetCodexQuota({ subscriptionID: 'missing' });
  assert.equal(h.calls.length, 0);
  h.defer();
  const first = h.renderHook().handleResetCodexQuota({ subscriptionID: 'second', resetID: 'second-two' });
  await h.renderHook().handleResetCodexQuota({ subscriptionID: 'second', resetID: 'second-two' });
  assert.equal(h.calls.length, 1);
  h.reject(); await first;
  assert.deepEqual(h.notices.map(entry => entry[0]), ['error']);
  await h.renderHook().handleResetCodexQuota({ subscriptionID: 'second', resetID: 'second-two' });
  assert.deepEqual(h.notices.map(entry => entry[0]), ['error', 'success']);
  assert.equal(h.calls.filter(entry => entry.document.includes('ResetChannelQuotaNow')).length, 2);
});

for (const origin of ['parent', 'child']) {
  test(`#0070: ${origin} pending survives independent rows and child remount, then releases for retry`, async () => {
    const h = await harness(['first', 'second']);
    const child = h.channel.subscriptions[1];
    const parentState = [], childState = [];
    const parent = () => h.renderHook(h.channel, parentState);
    const childHook = (state = childState) => h.renderHook(child, state);
    const target = { subscriptionID: 'second', resetID: 'second-two' };
    h.defer();
    const request = (origin === 'parent' ? parent() : childHook()).handleResetCodexQuota(target);
    await flush();
    try {
      const duplicates = [parent().handleResetCodexQuota(target), childHook().handleResetCodexQuota(target),
        childHook([]).handleResetCodexQuota({ ...target, resetID: 'second-one' })];
      await flush();
      assert.equal(h.calls.length, 1, 'same account must have one request across parent/child/remount and different credits');
      assert.equal(parent().isResetting, true);
      assert.equal(childHook().isResetting, true);
      assert.equal(childHook([]).isResetting, true, 'remounted child observes pending');
      assert.equal(h.renderHook(h.channel.subscriptions[0], []).isResetting, false, 'another subscription stays independent');
      assert.equal(h.renderHook({ ...child, channelID: 'other-channel' }, []).isResetting, false);
      h.reject();
      await Promise.all([request, ...duplicates]);
    } finally { h.release(); await request; }
    assert.equal(parent().isResetting, false);
    assert.equal(childHook([]).isResetting, false);
    await childHook([]).handleResetCodexQuota(target);
    assert.equal(h.calls.filter(call => call.document.includes('ResetChannelQuotaNow')).length, 2);
    assert.deepEqual(h.notices.map(entry => entry[0]), ['error', 'success']);
    assert.equal(h.queryClient.isMutating(), 0);
  });
}

test('#0070: synchronous duplicate invocation is blocked without blocking another real channel', async () => {
  const h = await harness(['only']);
  const first = h.renderHook(h.channel, []);
  const other = h.renderHook({ ...h.channel, channelID: 'other-channel' }, []);
  h.defer();
  const requests = [first.handleResetCodexQuota(), first.handleResetCodexQuota(), other.handleResetCodexQuota()];
  await flush();
  try {
    assert.deepEqual(h.calls.map(call => call.variables.channelID), ['real-channel', 'other-channel']);
  } finally { h.release(); await Promise.all(requests); }
  assert.equal(h.queryClient.isMutating(), 0);
  assert.equal(h.renderHook().isResetting, false);
});

test('a successful reset followed by a failed quota refresh must not emit a second contradictory reset toast', async () => {
  const h = await harness(['named-only']);
  h.failRefresh();
  await h.renderHook().handleResetCodexQuota({ subscriptionID: 'named-only', resetID: 'named-only-two' });
  assert.deepEqual(h.notices.map(entry => entry[0]), ['success']);
  assert.equal(h.invalidations.length, 1);
});

for (const ids of [[], ['named-only'], ['first', 'second']]) {
  test(`production quota hook preserves channel/subscription/display identities (${ids.length} subscriptions)`, async () => {
    const h = await harness(ids);
    assert.equal(h.channel.channelID, 'real-channel');
    assert.equal(h.channel.subscriptionID, ids.length === 1 ? ids[0] : undefined);
    assert.deepEqual((h.channel.subscriptions ?? []).map((row) => row.subscriptionID), ids);
    for (const row of h.channel.subscriptions ?? []) {
      assert.equal(row.channelID, 'real-channel');
      assert.notEqual(row.id, h.channel.id);
      assert.equal(row.name, `Name ${row.subscriptionID}`);
    }
    assert.equal(new Set((h.channel.subscriptions ?? []).map((row) => row.id)).size, ids.length);
  });
}

for (const ids of [['named-only'], ['first', 'second']]) {
  test(`production reset chooses subscription and specific credit without guessing (${ids.length})`, async () => {
    const h = await harness(ids);
    button(h.render(), 'quota.codex.resetNow')[0].props.onClick();
    assert.equal(h.calls.length, 0);
    let tree = h.render();
    if (ids.length > 1) {
      assert.equal(selectors(tree)[0].props.value, '');
      assert.equal(button(tree, 'quota.codex.resetNow').at(-1).props.disabled, true);
      selectors(tree)[0].props.onValueChange('second');
      tree = h.render();
    }
    const id = ids.at(-1);
    selectors(tree).at(-1).props.onValueChange(`${id}-two`);
    tree = h.render();
    const confirm = button(tree, 'quota.codex.resetNow').at(-1);
    assert.equal(confirm.props.disabled, false);
    confirm.props.onClick();
    await flush();
    assert.deepEqual(h.calls[0].variables, { channelID: 'real-channel', subscriptionID: id, resetID: `${id}-two` });
    assert.match(h.calls[0].document, /subscriptionID: \$subscriptionID, resetID: \$resetID/);
    assert.equal(h.notices[0][0], 'success');
    assert.equal(h.invalidations.length, 1);
  });
}

test('expanded child resets the real channel and selected subscription; pending blocks repeated requests and errors recover', async () => {
  const h = await harness(['first', 'second']);
  const child = h.channel.subscriptions[1];
  h.defer();
  button(h.render(child, true), 'quota.codex.resetNow')[0].props.onClick();
  selectors(h.render(child, true))[0].props.onValueChange('second-two');
  const confirm = button(h.render(child, true), 'quota.codex.resetNow').at(-1);
  confirm.props.onClick();
  confirm.props.onClick();
  await flush();
  assert.equal(h.calls.length, 1);
  assert.deepEqual(h.calls[0].variables, { channelID: 'real-channel', subscriptionID: 'second', resetID: 'second-two' });
  assert.equal(button(h.render(child, true), 'quota.codex.resetNow')[0].props.disabled, true);
  h.reject();
  await flush();
  assert.equal(h.notices[0][0], 'error');
  assert.equal(button(h.render(child, true), 'quota.codex.resetNow')[0].props.disabled, false);
});

test('cancel sends nothing and changing subscriptions clears the previously selected credit', async () => {
  const h = await harness(['first', 'second']);
  button(h.render(), 'quota.codex.resetNow')[0].props.onClick();
  selectors(h.render())[0].props.onValueChange('first');
  selectors(h.render())[1].props.onValueChange('first-two');
  assert.equal(button(h.render(), 'quota.codex.resetNow').at(-1).props.disabled, false);
  selectors(h.render())[0].props.onValueChange('second');
  assert.equal(selectors(h.render())[1].props.value, '');
  assert.equal(button(h.render(), 'quota.codex.resetNow').at(-1).props.disabled, true);
  button(h.render(), 'quota.codex.resetCancel')[0].props.onClick();
  await flush();
  assert.equal(h.calls.length, 0);
  button(h.render(), 'quota.codex.resetNow')[0].props.onClick();
  assert.equal(selectors(h.render())[0].props.value, '');
});

test('transient reset metadata errors remain retryable and expired-only credits stay disabled', async () => {
  const h = await harness(['named-only']);
  h.channel.subscriptions[0].quotaStatus.quotaData._resets = { supported: true, resets: [], error: 'temporary' };
  button(h.render(), 'quota.codex.resetNow')[0].props.onClick();
  await flush();
  assert.deepEqual(h.calls[0].variables, { channelID: 'real-channel', subscriptionID: 'named-only', resetID: null });
  h.channel.subscriptions[0].quotaStatus.quotaData._resets = { supported: true, resets: [{ ...credit('expired'), expiresAt: '2000-01-01T00:00:00Z' }] };
  assert.equal(button(h.render(), 'quota.codex.resetNow')[0].props.disabled, true);
});

for (const ids of [[], ['named-only'], ['first', 'second']]) {
  test(`Claude production row and redeem preserve exact subscription and credit (${ids.length})`, async () => {
    const h = await harness(ids, 'claudecode');
    const row = ids.length > 1 ? h.channel.subscriptions[1] : h.channel;
    if (ids.length > 1) assert.equal(h.renderCredits(), undefined, 'an aggregate row must not redeem an arbitrary account');
    const tree = h.renderCredits(row, ids.length > 1);
    const actions = button(tree, 'quota.claude.useReset');
    const action = actions.at(-1);
    assert.equal(action.props.disabled, false);
    await action.props.onClick();
    const id = ids.at(-1);
    assert.deepEqual(h.calls[0].variables, {
      channelID: 'real-channel', subscriptionID: id ?? null, resetID: id ? `${id}-two` : 'aggregate-credit',
    });
    assert.match(h.calls[0].document, /subscriptionID: \$subscriptionID, resetID: \$resetID/);
    assert.equal(h.notices[0][0], 'success');
    assert.equal(h.invalidations.length, 1);
  });
}

test('Claude redeem disables all grants while pending and recovers after a transport error', async () => {
  const h = await harness(['named-only'], 'claudecode');
  h.defer();
  const request = button(h.renderCredits(), 'quota.claude.useReset')[1].props.onClick();
  await flush();
  assert.ok(elements(h.renderCredits(), (el) => !!el.props.onClick).every((el) => el.props.disabled));
  h.reject();
  await request;
  assert.equal(h.notices[0][0], 'error');
  assert.equal(h.invalidations.length, 1);
  assert.equal(button(h.renderCredits(), 'quota.claude.useReset')[1].props.disabled, false);
});

test('legacy reset adapter sends null optional IDs instead of inventing a subscription', async () => {
  const h = await harness([]);
  await (await loadProduction('../features/system/data/quotas.ts', {
    graphqlRequest: async (_document, variables) => h.calls.push({ variables }),
  })).resetChannelQuotaNow('real-channel', {});
  assert.deepEqual(h.calls[0].variables, { channelID: 'real-channel', subscriptionID: null, resetID: null });
});
