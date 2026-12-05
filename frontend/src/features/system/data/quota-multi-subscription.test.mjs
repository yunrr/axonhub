// Execute the production subscription adapter, quota query parser and expandable UI.
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import test from 'node:test';
import React from 'react';
import ts from 'typescript';
const root = path.resolve(import.meta.dirname, '../../../../../');
const read = relativePath => fs.readFileSync(path.join(root, relativePath), 'utf8');
let serial = 0;
async function load(relativePath, bindings) {
  const source = read(relativePath);
  const ast = ts.createSourceFile(relativePath, source, ts.ScriptTarget.Latest, true, ts.ScriptKind.TSX);
  const key = `__subscriptionContract${serial++}`;
  globalThis[key] = { React, ...bindings };
  const text = `const { ${Object.keys(globalThis[key]).join(', ')} } = globalThis.${key};\n` +
    ast.statements.filter(node => !ts.isImportDeclaration(node)).map(node => node.getText(ast)).join('\n');
  const { outputText } = ts.transpileModule(text, { compilerOptions: { jsx: ts.JsxEmit.React, target: ts.ScriptTarget.ES2023, module: ts.ModuleKind.ESNext } });
  return import(`data:text/javascript;base64,${Buffer.from(outputText).toString('base64')}`);
}
const helper = await load('frontend/src/features/system/data/quota-subscriptions.ts', {});

test('provider quota data preserves every subscription snapshot, exact channel identity and legacy compatibility', async () => {
  let quotaData;
  const module = await load('frontend/src/features/system/data/quotas.ts', { ...helper, useMemo: fn => fn(), useQuery: () => ({ data: {
    queryChannels: { edges: [{ node: { id: 'real-channel', name: 'Channel', type: 'codex', orderingWeight: 1, settings: null, disabledAPIKeys: [],
      providerQuotaStatus: { status: 'available', ready: true, nextResetAt: null, providerType: 'codex', quotaData } } }] },
  } }) });
  for (const ids of [[], ['only'], ['first', 'second']]) {
    const snapshots = ids.map((id, index) => ({ id, name: `Subscription ${id}`, status: index ? 'unknown' : 'available', ready: index === 0,
      quotaData: { _resets: { supported: true, resets: [{ id: `${id}-credit` }] } } }));
    quotaData = ids.length ? { _subscriptions: [...snapshots, null, { id: 'bad', quotaData: [] }] } : {};
    const channel = module.useProviderQuotaStatuses().channels[0];
    assert.equal(channel.channelID, 'real-channel');
    assert.equal(channel.subscriptionID, ids.length === 1 ? 'only' : undefined);
    assert.deepEqual((channel.subscriptions ?? []).map(row => row.subscriptionID), ids);
    for (const [index, row] of (channel.subscriptions ?? []).entries()) {
      assert.equal(row.channelID, 'real-channel');
      assert.equal(row.id, `real-channel:${ids[index]}`);
      assert.equal(row.name, snapshots[index].name);
      assert.equal(row.quotaStatus.status, snapshots[index].status);
      assert.deepEqual(row.quotaStatus.quotaData._resets, snapshots[index].quotaData._resets);
    }
    if (ids.length > 1) assert.equal(helper.getSubscriptionResetQuota(channel), undefined, 'multiple subscriptions must not default to the first');
  }
});

test('provider quota popover mounts every subscription only after expansion and supports collapse/empty state', async () => {
  let expanded = false;
  const rows = [];
  const { QuotaSubscriptions } = await load('frontend/src/components/quota-subscriptions.tsx', {
    useId: () => 'subscription-list', useState: () => [expanded, fn => { expanded = fn(expanded); }],
    useTranslation: () => ({ t: (key, values) => `${key}:${values?.count ?? ''}` }), ChevronDown: 'i', ChevronRight: 'i',
  });
  const props = { subscriptions: [{ id: 'display-a', subscriptionID: 'a' }, { id: 'display-b', subscriptionID: 'b' }],
    renderRow: row => { rows.push(row.subscriptionID); return React.createElement('span', { key: row.id }, row.subscriptionID); } };
  assert.equal(QuotaSubscriptions({ ...props, subscriptions: undefined }), null);
  let tree = QuotaSubscriptions(props);
  let toggle = React.Children.toArray(tree.props.children)[0];
  assert.equal(toggle.type, 'button');
  assert.equal(toggle.props.type, 'button');
  assert.equal(toggle.props['aria-expanded'], false);
  assert.equal(toggle.props['aria-controls'], 'subscription-list');
  assert.deepEqual(rows, []);
  toggle.props.onClick();
  tree = QuotaSubscriptions(props);
  toggle = React.Children.toArray(tree.props.children)[0];
  assert.equal(toggle.props['aria-expanded'], true);
  assert.deepEqual(rows, ['a', 'b']);
  toggle.props.onClick();
  QuotaSubscriptions(props);
  assert.deepEqual(rows, ['a', 'b'], 'collapsed rows must not remain mounted');
});
