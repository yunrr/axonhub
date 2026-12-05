// 职责: 执行个人 OAuth hook、列表和生产目录 handler，验证旧条目回显与草稿请求边界。
// 关联文件:
//   frontend/src/features/channels/components/channels-action-dialog.tsx
//   frontend/src/features/channels/hooks/use-oauth-subscriptions.ts
//   frontend/src/features/channels/components/oauth-subscription-list.tsx
// 注意事项: React 调度/UI primitives 隔离；不挂载 DOM，不调用网络或刷新真实凭证。
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { createRequire, registerHooks } from 'node:module';
import test from 'node:test';
import ts from 'typescript';
import { loadChannelSchema } from '../data/load-channel-schema.mjs';

const require = createRequire(import.meta.url);
await loadChannelSchema();
const oauthURL = new URL('../data/oauth-entries.ts', import.meta.url).href;
const resolver = registerHooks({ resolve(specifier, context, next) {
  return context.parentURL === oauthURL && specifier === './schema'
    ? { url: new URL('../data/schema.ts', import.meta.url).href, shortCircuit: true } : next(specifier, context);
} });
const oauth = await import(oauthURL);
resolver.deregister();
const astOf = (path) => ts.createSourceFile(path, readFileSync(new URL(path, import.meta.url), 'utf8'), ts.ScriptTarget.Latest, true, ts.ScriptKind.TSX);
const ast = astOf('./channels-action-dialog.tsx');
function execute(source, deps) {
  const output = ts.transpileModule(source, { compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2023, jsx: ts.JsxEmit.ReactJSX } }).outputText;
  const exports = {};
  new Function(...Object.keys(deps), 'exports', 'require', output)(...Object.values(deps), exports, require);
  return exports;
}
function variable(name) {
  let found;
  function visit(node) {
    if (ts.isVariableDeclaration(node) && node.name.getText(ast) === name) found = node.initializer;
    ts.forEachChild(node, visit);
  }
  visit(ast);
  assert.ok(found, name);
  return found;
}
const fn = (name) => ast.statements.find((node) => ts.isFunctionDeclaration(node) && node.name?.text === name).getText(ast);
function moduleWithoutImports(file, deps) {
  const parsed = astOf(file);
  return execute(parsed.statements.filter((node) => !ts.isImportDeclaration(node)).map((node) => node.getText(parsed)).join('\n'), deps);
}
const translate = (key) => key;
const useTranslation = () => ({ t: translate });
const flat = (node) => !node || typeof node !== 'object' ? [] : [node, ...[node.props?.children].flat(Infinity).flatMap(flat)];
const entry = { id: 'named-fixture', name: 'Named fixture', projectId: 'project-fixture', credentials: { accessToken: 'access-fixture', refreshToken: 'refresh-fixture', expiresAt: '2020-01-01T00:00:00Z' } };

test('production edit/duplicate defaults echo full named and legacy credentials; new forms start clean', () => {
  const defaults = variable('form').arguments[0].properties.find((node) => node.name?.getText(ast) === 'defaultValues').initializer;
  const row = { type: 'codex', baseURL: 'https://saved.invalid', name: 'fixture', credentials: { oauths: [entry], apiKey: '{"tokens":{"access_token":"legacy"}}' }, supportedModels: ['fixture'], defaultTestModel: 'fixture' };
  for (const mode of ['edit', 'duplicate', 'new']) {
    const deps = { isEdit: mode === 'edit', currentRow: mode === 'edit' ? row : undefined, duplicateFromRow: mode === 'duplicate' ? row : undefined, derivedChannelType: 'codex', getInitialBaseURL: (value) => value.baseURL, getDefaultBaseURL: () => 'https://official.invalid' };
    const actual = execute(`export const values = ${defaults.getText(ast)};`, deps).values;
    if (mode === 'new') {
      assert.equal(actual.credentials.oauths, undefined);
      assert.equal(actual.credentials.apiKey, undefined);
    } else {
      assert.deepEqual(actual.credentials.oauths, [entry]);
      assert.equal(actual.credentials.apiKey, row.credentials.apiKey);
      assert.equal(actual.name, row.name);
    }
  }
});

test('real auth.json import handler retains input on decode or validation failure and clears only after append succeeds', async () => {
  const raw = '{"tokens":{"access_token":"cli-access","refresh_token":"cli-refresh"}}';
  for (const outcome of ['decode-error', 'invalid-entry', 'success']) {
    const calls = [], clears = [], appended = [];
    const deps = {
      codexAuthJSONText: raw,
      codexDecodeAuthJSON: async (input) => { calls.push(input); if (outcome === 'decode-error') throw new Error('fixture'); return { credentials: outcome === 'invalid-entry' ? '{}' : '{"access_token":"imported-access"}' }; },
      appendOAuthSubscription: (text) => { appended.push(text); return !('error' in oauth.parseOAuthCredentialText(text)); },
      setCodexAuthJSONText: (text) => clears.push(text), toast: { success: () => {}, error: () => {} }, t: translate,
    };
    await execute(`export const apply = ${variable('applyCodexAuthJSON').arguments[0].getText(ast)};`, deps).apply();
    assert.deepEqual(calls, [{ auth_json: raw }]);
    assert.deepEqual(clears, outcome === 'success' ? [''] : []);
    assert.equal(appended.length, outcome === 'decode-error' ? 0 : 1);
  }
});

test('private subscription hook performs real form writes for append/remove, protects legacy and invalid input', () => {
  const values = { apiKey: '{"tokens":{"access_token":"legacy-access","refresh_token":"legacy-refresh"}}', oauths: [] };
  const writes = [], errors = [], infos = [];
  const form = {
    getValues: (path) => values[path.split('.').at(-1)],
    watch: (path) => values[path.split('.').at(-1)],
    setValue: (path, value, options) => { values[path.split('.').at(-1)] = value; writes.push({ path, value, options }); },
    clearErrors: () => {},
  };
  const { useOAuthSubscriptions } = moduleWithoutImports('../hooks/use-oauth-subscriptions.ts', {
    useCallback: (callback) => callback, useTranslation, appendOAuthEntry: oauth.appendOAuthEntry,
    toast: { error: (m) => errors.push(m), info: (m) => infos.push(m), success: () => {} },
  });
  const hook = useOAuthSubscriptions(form);
  const raw = '{"access_token":"new-access","refresh_token":"new-refresh","project_id":"project"}';
  assert.equal(hook.appendOAuthSubscription('{'), false);
  assert.equal(writes.length, 0);
  assert.equal(errors.length, 1);
  assert.equal(hook.appendOAuthSubscription(raw), true);
  assert.equal(values.apiKey, undefined);
  assert.equal(values.oauths[0].id, '__oauth__');
  const nextID = values.oauths[1].id;
  assert.equal(values.oauths[1].projectId, 'project');
  assert.equal(hook.appendOAuthSubscription(raw), true);
  assert.equal(infos.length, 1);
  assert.equal(values.oauths.length, 2);
  hook.removeOAuthSubscription(nextID);
  assert.deepEqual(values.oauths.map((item) => item.id), ['__oauth__']);
  assert.ok(writes.filter((write) => write.path.endsWith('oauths')).every((write) => write.options.shouldDirty && write.options.shouldValidate));
});

test('small subscription list preserves order/names, hides token JSON, uses button semantics and removes exact ID', () => {
  const { OAuthSubscriptionList } = moduleWithoutImports('./oauth-subscription-list.tsx', { X: 'svg', Badge: 'span', useTranslation });
  const removed = [];
  assert.equal(OAuthSubscriptionList({ entries: [], onRemove: () => {} }), null);
  const tree = OAuthSubscriptionList({ entries: [entry, { ...entry, id: 'second', name: '' }], onRemove: (id) => removed.push(id), disabled: true });
  const buttons = flat(tree).filter((node) => node.type === 'button');
  assert.equal(buttons.length, 2);
  assert.ok(buttons.every((button) => button.props.type === 'button' && button.props.disabled && button.props['aria-label']));
  buttons[1].props.onClick(); // Handler identity only; browser disabled dispatch is a DOM responsibility.
  assert.deepEqual(removed, ['second']);
  assert.ok(JSON.stringify(tree).includes('Named fixture'));
  assert.ok(!JSON.stringify(tree).includes('access-fixture'));
});

test('named Codex and Claude channels echo official mode, canonical Codex URL and legacy CLI identity', () => {
  const helpers = execute([fn('isOfficialCodexChannel'), fn('isOfficialClaudeCodeChannel'), fn('isClaudeCodeOAuthCredential'), fn('getSavedAuthMode'), fn('getInitialBaseURL'), fn('extractCodexAuthJSONText'), fn('getSavedCodexAuthJSONText'), 'export { getSavedAuthMode, getInitialBaseURL, getSavedCodexAuthJSONText };'].join('\n'), { getDefaultBaseURL: (type) => `https://${type}.invalid`, toHttpBaseURL: (v) => v });
  for (const type of ['codex', 'claudecode']) assert.equal(helpers.getSavedAuthMode({ type, credentials: { oauths: [entry] } }), 'official');
  assert.equal(helpers.getInitialBaseURL({ type: 'codex', baseURL: 'https://relay.invalid', credentials: { oauths: [entry] } }), 'https://codex.invalid');
  const raw = '{"tokens":{"access_token":"access","refresh_token":"refresh"}}';
  assert.equal(helpers.getSavedCodexAuthJSONText({ type: 'codex', credentials: { apiKey: raw } }), raw);
  assert.equal(helpers.getSavedAuthMode({ type: 'codex', credentials: { apiKeys: ['plain-fixture'] } }), 'third-party');
});

function catalogHarness({ type = 'codex', authMode = 'official', entries = [entry], apiKey, apiKeys = [], saved = false, dirty = false, savedBaseURL = 'https://catalog.invalid', response = { models: [] } } = {}) {
  const calls = [], notices = [], state = {};
  const values = { type, baseURL: 'https://catalog.invalid', 'credentials.oauths': entries, 'credentials.apiKey': apiKey, 'credentials.apiKeys': apiKeys };
  const deps = {
    ...oauth, alwaysOAuthProviderKeys: oauth.ALWAYS_OAUTH_CHANNEL_TYPES,
    form: { getValues: (key) => values[key], formState: { dirtyFields: dirty ? { credentials: { oauths: true } } : {} } },
    getModelFetchBaseURL: (_f, url) => url, selectedApiFormat: 'openai/responses', realtimeHost: undefined,
    catalogGeneration: { current: 0 }, authMode, isEdit: saved, currentRow: saved ? { id: 'saved-channel', baseURL: savedBaseURL } : undefined,
    keepSavedClaudeOAuth: type === 'claudecode' && saved && !dirty, proxyType: 'environment', proxyConfig: {},
    fetchModels: { mutateAsync: async (input) => { calls.push(input); return response; } },
    toast: { error: (msg) => notices.push(msg) },
  };
  for (const name of ['ModelCatalog', 'FetchedModels', 'FetchedModelPrices', 'UseFetchedModels', 'ShowFetchedModelsPanel', 'ShowSupportedModelsPanel', 'ShowApiKeysPanel', 'SelectedFetchedModels', 'FetchedModelsSearch', 'ShowNotAddedModelsOnly', 'ApplyPatternFilter']) deps[`set${name}`] = (value) => { state[name] = value; };
  const source = [fn('isClaudeCodeOAuthCredential'), fn('parseOauthToken'), fn('getFetchModelsApiKey'), `export const run = ${variable('handleFetchModels').arguments[0].getText(ast)};`].join('\n');
  return { calls, notices, state, run: execute(source, deps).run };
}

for (const type of ['codex', 'claudecode']) {
  test(`${type} saved named catalog sends channelID and never serializes stale saved tokens`, async () => {
    const h = catalogHarness({ type, saved: true });
    await h.run();
    assert.equal(h.calls[0].channelID, 'saved-channel');
    assert.equal(h.calls[0].apiKey, undefined);
  });
  test(`${type} expired unsaved named draft sends only its own JSON, with no persisted refresh identity`, async () => {
    const h = catalogHarness({ type, saved: true, dirty: true });
    await h.run();
    assert.equal(h.calls[0].channelID, undefined);
    const sent = JSON.parse(h.calls[0].apiKey);
    assert.equal(sent.access_token, entry.credentials.accessToken);
    assert.equal(sent.expires_at, entry.credentials.expiresAt);
    assert.equal(sent.project_id, entry.projectId);
    assert.equal(sent.id, undefined);
  });
}

test('changing a named OAuth endpoint cannot borrow persisted refresh identity from its previous endpoint', async () => {
  for (const type of ['codex', 'claudecode']) {
    const h = catalogHarness({ type, saved: true, savedBaseURL: 'https://previous.invalid' });
    await h.run();
    assert.equal(h.calls[0].channelID, undefined);
    assert.equal(JSON.parse(h.calls[0].apiKey).access_token, entry.credentials.accessToken);
  }
});

test('raw CLI auth.json, keyless relay and plain third-party catalog inputs retain their own modes', async () => {
  const raw = '{"tokens":{"access_token":"cli-access","refresh_token":"cli-refresh"}}';
  const cli = catalogHarness({ entries: [], apiKey: raw, authMode: 'auth-json' });
  await cli.run();
  assert.equal(cli.calls[0].apiKey, raw);
  for (const keys of [[], ['relay-fixture']]) {
    const relay = catalogHarness({ authMode: 'third-party', apiKeys: keys });
    await relay.run();
    assert.equal(relay.calls[0].apiKey, keys[0]);
  }
});

test('catalog fallback produces one inline Codex notice and no hook toast; empty/error results execute real handler state', async () => {
  const response = { models: [], fallback: true, codexCatalogVersion: null, codexCatalogSkippedReason: 'no_credentials', fallbackReason: null };
  const h = catalogHarness({ response });
  await h.run();
  assert.deepEqual(h.state.FetchedModels, []);
  assert.deepEqual(h.state.SelectedFetchedModels, []);
  assert.equal(h.state.ModelCatalog.skippedReason, 'no_credentials');
  const channels = astOf('../data/channels.ts');
  let success;
  function find(node) {
    if (ts.isPropertyAssignment(node) && node.name.getText(channels) === 'onSuccess') success = node.initializer;
    ts.forEachChild(node, find);
  }
  const fetchHook = channels.statements.find((node) => ts.isFunctionDeclaration(node) && node.name?.text === 'useFetchModels');
  assert.ok(fetchHook);
  find(fetchHook);
  assert.ok(success);
  execute(`export const success = ${success.getText(channels)};`, { toast: { error: () => h.notices.push('error'), warning: () => h.notices.push('warning'), success: () => h.notices.push('success') }, t: translate }).success(response, { channelType: 'codex' });
  let notice;
  function findNotice(node) {
    if (ts.isJsxExpression(node) && node.expression?.getText(ast).includes("modelCatalog?.provider === 'codex' && modelCatalog.fallback")) notice = node.expression;
    ts.forEachChild(node, findNotice);
  }
  findNotice(ast);
  assert.ok(notice);
  const rendered = execute(`export const notice = ${notice.getText(ast)};`, { modelCatalog: h.state.ModelCatalog, t: translate }).notice;
  assert.equal(flat(rendered).filter((node) => node.type === 'p').length, 1);
  assert.deepEqual(h.notices, []);
  const error = catalogHarness({ response: { models: [], error: 'synthetic failure' } });
  await error.run();
  assert.deepEqual(error.notices, ['synthetic failure']);
  assert.equal(error.state.FetchedModels, undefined);
});
