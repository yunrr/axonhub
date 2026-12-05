// 职责: 将真实渠道写入边界捕获的变量交给后端可执行 schema 校验，锁定 OAuth 本地元数据隔离。
// 关联文件:
//   frontend/src/features/channels/data/channels.ts
//   frontend/src/features/channels/data/oauth-entries.ts
//   frontend/src/features/channels/components/channels-api-key-management-dialog.tsx
//   internal/server/gql/oauth_input_contract_test.go
// 注意事项: 仅合成凭证；mutation 在发送边界截获并失败，不模拟保存成功，不执行 resolver。
import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { readFileSync } from 'node:fs';
import { createRequire, registerHooks } from 'node:module';
import { fileURLToPath } from 'node:url';
import test from 'node:test';
import ts from 'typescript';
import { loadChannelSchema } from './load-channel-schema.mjs';

const require = createRequire(import.meta.url);
const schema = await loadChannelSchema();
const oauthURL = new URL('./oauth-entries.ts', import.meta.url).href;
const resolver = registerHooks({ resolve(specifier, context, next) {
  return context.parentURL === oauthURL && specifier === './schema'
    ? { url: new URL('./schema.ts', import.meta.url).href, shortCircuit: true } : next(specifier, context);
} });
const oauth = await import(oauthURL);
resolver.deregister();
const root = fileURLToPath(new URL('../../../../../', import.meta.url));
const astOf = (file) => ts.createSourceFile(file, readFileSync(new URL(file, import.meta.url), 'utf8'), ts.ScriptTarget.Latest, true, ts.ScriptKind.TSX);
function execute(source, modules = {}, bindings = {}) {
  const output = ts.transpileModule(source, { compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2023 } }).outputText;
  const exports = {};
  new Function('require', 'exports', ...Object.keys(bindings), output)((name) => {
    if (name in modules) return modules[name];
    throw Error(`Unexpected dependency: ${name}`);
  }, exports, ...Object.values(bindings));
  return exports;
}
function initializer(file, name) {
  const ast = astOf(file);
  let value;
  function visit(node) {
    if (ts.isVariableDeclaration(node) && node.name.getText(ast) === name) value = node.initializer;
    ts.forEachChild(node, visit);
  }
  visit(ast);
  assert.ok(value, name);
  return value.getText(ast);
}
function deepFreeze(value) {
  if (value && typeof value === 'object') { Object.values(value).forEach(deepFreeze); Object.freeze(value); }
  return value;
}
const translate = (key) => key;
const stop = new Error('synthetic mutation capture');
function boundary() {
  const requests = [];
  const stored = { id: 'fixture-channel', type: 'codex', name: 'fixture', baseURL: 'https://fixture.invalid', status: 'enabled', createdAt: '', updatedAt: '', defaultTestModel: 'fixture' };
  const modules = {
    react: { useEffect() {} }, zod: require('zod'),
    '@tanstack/react-query': { useMutation: (options) => ({ mutateAsync: options.mutationFn }), useQueryClient: () => ({ invalidateQueries() {} }) },
    '@/gql/graphql': { graphqlRequest: async (query, variables) => {
      if (query.includes('query QueryChannels(')) return { queryChannels: { edges: [{ node: stored, cursor: 'fixture' }], pageInfo: { hasNextPage: false, hasPreviousPage: false }, totalCount: 1 } };
      requests.push({ query, variables });
      throw stop;
    } },
    '@/gql/pagination': { pageInfoSchema: require('zod').z.object({ hasNextPage: require('zod').z.boolean(), endCursor: require('zod').z.string().optional().nullable() }) },
    'react-i18next': { useTranslation: () => ({ t: translate }) }, sonner: { toast: {} },
    '@/stores/projectStore': {}, '@/hooks/use-error-handler': { useErrorHandler: () => ({ handleError() {} }) },
    '../utils/merge': { mergeChannelSettingsForUpdate: (current, patch) => ({ ...current, ...patch }) },
    './channel-query-error': {}, './schema': schema, './oauth-entries': oauth,
  };
  const api = execute(readFileSync(new URL('./channels.ts', import.meta.url), 'utf8'), modules);
  return { api, requests };
}
const rawSnake = '{"tokens":{"access_token":"fixture-access","refresh_token":"fixture-refresh","account_id":"fixture-account","client_id":"fixture-client","expires_at":1700000000,"token_type":"Bearer","scopes":["read","write"]},"project_id":"fixture-project"}';
const rawCamel = '{"accessToken":"camel-access","refreshToken":"camel-refresh","accountID":"camel-account","clientID":"camel-client","expiresAt":"2030-01-01T00:00:00Z","tokenType":"Bearer","scopes":[]}';
const createInput = (credentials) => ({ type: 'codex', name: 'fixture', supportedModels: [], defaultTestModel: 'fixture', credentials });

function formEntries(raw) {
  // Execute the same append hook and named-draft normalization used by the form.
  const values = { apiKey: undefined, oauths: [] };
  const ast = astOf('../hooks/use-oauth-subscriptions.ts');
  const source = ast.statements.filter(node => !ts.isImportDeclaration(node)).map(node => node.getText(ast)).join('\n');
  const { useOAuthSubscriptions } = execute(source, {}, {
    useCallback: (callback) => callback, useTranslation: () => ({ t: translate }),
    appendOAuthEntry: oauth.appendOAuthEntry, toast: { success() {}, info() {}, error() {} },
  });
  const form = {
    getValues: (path) => values[path.split('.').at(-1)], watch: (path) => values[path.split('.').at(-1)],
    setValue: (path, value) => { values[path.split('.').at(-1)] = value; }, clearErrors() {},
  };
  assert.equal(useOAuthSubscriptions(form).appendOAuthSubscription(raw), true);
  return oauth.normalizeOAuthEntries(values.oauths);
}

async function bulkImport(api, raw, existing) {
  const local = { entries: existing, text: raw };
  const handler = execute(`export const run = ${initializer('../components/channels-api-key-management-dialog.tsx', 'handleBulkImportOAuthSubscriptions')};`, {}, {
    bulkImportText: raw, localEntries: existing, legacyOAuthEntry: undefined, isOAuthSubscriptionChannel: true,
    parseOAuthCredentialText: oauth.parseOAuthCredentialText, credentialToken: oauth.credentialTokenOf,
    updateChannel: api.useUpdateChannel(), currentRow: { id: 'fixture-channel' },
    setLocalEntries: (entries) => { local.entries = entries; }, setBulkImportText: (text) => { local.text = text; },
    toast: { success() {}, error() {} }, t: translate,
  }).run;
  await handler();
  // The transport rejection must not clear the user's import text or replace local drafts.
  assert.equal(local.text, raw);
  assert.equal(local.entries, existing);
}

test('actual create/copy/update/bulk variables obey the executable backend OAuth input contract', () => {
  return (async () => {
    const { api, requests } = boundary();
    const queries = {}, cases = [], captures = [];
    async function capture(name, invoke, input) {
      const before = structuredClone(input);
      deepFreeze(input);
      const count = requests.length;
      await assert.rejects(() => invoke(input), error => error === stop);
      assert.equal(requests.length, count + 1, name);
      assert.deepEqual(input, before, `${name}: caller drafts must remain unchanged`);
      const request = requests.at(-1);
      const key = request.query.match(/mutation\s+(\w+)/)[1];
      queries[key] = request.query;
      cases.push({ name, query: key, variables: request.variables });
      captures.push({ name, input, request });
      return request;
    }
    const snakeEntries = formEntries(rawSnake);
    const camelEntries = formEntries(rawCamel);
    const namedInput = createInput({ oauths: snakeEntries });
    await capture('form_create_snake_account', input => api.useCreateChannel().mutateAsync(input), namedInput);
    await capture('form_copy_camel_account', input => api.useDuplicateChannel().mutateAsync({ sourceID: 'fixture-source', input }), createInput({ oauths: camelEntries }));
    const legacy = oauth.parseOAuthCredentialText(rawSnake).entry.credentials;
    await capture('legacy_oauth_update', input => api.useUpdateChannel().mutateAsync({ id: 'fixture-channel', input }), { credentials: { oauth: legacy } });
    await capture('form_edit_settings_full_update', input => api.useUpdateChannelSettings().mutateAsync({ id: 'fixture-channel', input, patch: {} }), { credentials: { oauth: legacy, oauths: snakeEntries }, name: 'edited' });
    const beforeBulk = requests.length;
    const existing = deepFreeze([oauth.parseOAuthCredentialText(rawCamel).entry]);
    await bulkImport(api, rawSnake, existing);
    assert.equal(requests.length, beforeBulk + 1);
    const management = requests.at(-1);
    queries.UpdateChannel = management.query;
    cases.push({ name: 'management_bulk_import_both_accounts', query: 'UpdateChannel', variables: management.variables });
    assert.equal(existing[0].credentials.accountID, 'camel-account');

    const ordinary = { apiKey: 'fixture-key', apiKeys: ['fixture-a', ''], managementApiKey: 'fixture-management', gcp: { region: '', projectID: 'fixture-project', jsonData: '{}' }, vertexApiKeys: [{ region: 'global', projectID: 'fixture-project', apiKey: 'fixture-vertex' }], vertexServiceAccounts: [{ region: 'global', projectID: 'fixture-project', jsonData: '{}' }] };
    const ordinaryRequest = await capture('ordinary_credentials_unchanged', input => api.useCreateChannel().mutateAsync(input), createInput(ordinary));
    assert.deepEqual(ordinaryRequest.variables.input.credentials, ordinary);
    await capture('bulk_create_api_keys', input => api.useBulkCreateChannels().mutateAsync(input), { type: 'codex', name: 'fixture', apiKeys: ['fixture-key', ''], supportedModels: [], defaultTestModel: 'fixture' });
    for (const [name, input] of Object.entries({ absent: {}, undefined: { credentials: undefined }, null: { credentials: null }, empty: { credentials: {} }, oauth_null: { credentials: { oauth: null, oauths: null } }, oauth_empty: { credentials: { oauth: {}, oauths: [] } }, optional_fields: { credentials: { oauths: [{ id: 'fixture-empty', name: '', projectId: null, credentials: { accessToken: '', refreshToken: null, clientID: '', expiresAt: null, tokenType: undefined, scopes: [] } }, { id: 'fixture-null', name: null, projectId: '', credentials: null }, { id: 'fixture-absent' }] } } })) {
      const captured = await capture(`semantics_${name}`, value => api.useUpdateChannel().mutateAsync({ id: 'fixture-channel', input: value }), input);
      assert.deepEqual(captured.variables.input, input, `${name}: preserve null/undefined/empty semantics`);
    }
    for (const [name, credentials] of Object.entries({ legacy: { oauth: { accessToken: 'fixture-access', accountID: 'fixture-account' } }, named: { oauths: [{ id: 'fixture', credentials: { refreshToken: 'fixture-refresh', accountID: 'fixture-account' } }] }, snake: { oauth: { accessToken: 'fixture-access', account_id: 'fixture-account' } } })) {
      cases.push({ name: `unmapped_${name}_negative_control`, query: 'UpdateChannel', variables: { id: 'fixture-channel', input: { credentials } }, expectError: name === 'snake' ? 'account_id' : 'accountID' });
    }
    const payload = JSON.stringify({ queries, cases });
    assert.ok(payload.length < 30000, 'bounded synthetic environment transport');
    const command = ['test', './internal/server/gql', '-run', '^TestOAuthInputContract$', '-vet=off', '-count=1', '-timeout=180s', '-v'];
    console.log(`Schema bridge: go ${command.join(' ')}; ${cases.length} actual-variable/control cases`);
    try {
      const stdout = execFileSync('go', command, { cwd: root, env: { ...process.env, AXONHUB_OAUTH_INPUT_CONTRACT: payload }, encoding: 'utf8', timeout: 240000, maxBuffer: 8 * 1024 * 1024 });
      console.log(stdout);
    } catch (error) {
      if (error.stdout) console.log(error.stdout);
      if (error.stderr) console.log(error.stderr);
      throw Error(`Executable schema rejected captured production variables (go exit ${error.status})`);
    }
    // These are preservation assertions, not a hand-built replacement for schema validation.
    for (const { input, request } of captures.filter(value => value.input.credentials?.oauths?.[0]?.credentials?.accountID)) {
      const before = input.credentials.oauths[0], sent = request.variables.input.credentials.oauths[0];
      assert.equal(sent.id, before.id);
      assert.equal(sent.name, before.name);
      assert.equal(sent.projectId, before.projectId);
      const { accountID, ...supported } = before.credentials;
      assert.deepEqual(sent.credentials, supported);
      assert.equal(before.credentials.accountID, accountID);
      assert.equal(JSON.parse(oauth.oauthEntryCredentialJSON(before)).account_id, accountID);
    }
    assert.equal(snakeEntries[0].name, 'fixture-account');
    assert.equal(management.variables.input.credentials.oauths.length, 2);
  })();
});
