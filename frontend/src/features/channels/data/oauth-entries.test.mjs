// 职责: 执行 OAuth 条目生产模块，验证导入、稳定身份、旧格式迁移和提交映射。
// 关联文件:
//   frontend/src/features/channels/data/oauth-entries.ts
import assert from 'node:assert/strict';
import { registerHooks } from 'node:module';
import test from 'node:test';
import { loadChannelSchema } from './load-channel-schema.mjs';

await loadChannelSchema();
const oauthURL = new URL('./oauth-entries.ts', import.meta.url).href;
const resolver = registerHooks({ resolve(specifier, context, next) {
  return context.parentURL === oauthURL && specifier === './schema'
    ? { url: new URL('./schema.ts', import.meta.url).href, shortCircuit: true } : next(specifier, context);
} });
const oauth = await import(oauthURL);
resolver.deregister();
const raw = JSON.stringify({ access_token: 'fixture-access', refresh_token: 'fixture-refresh', project_id: 'project-fixture', email: 'account-fixture' });

// Deliberately synthetic: never read browser credentials or send network requests.
test('OAuth import accepts snake/camel/CLI auth.json and carries account, project, scopes and normalized expiry', () => {
  const { entry } = oauth.parseOAuthCredentialText(JSON.stringify({ tokens: { access_token: 'access', refresh_token: 'refresh', account_id: 'account', scopes: ['read'] }, projectID: 'project', expires_at: 1700000000 }));
  assert.equal(entry.name, 'account');
  assert.equal(entry.projectId, 'project');
  assert.deepEqual(entry.credentials.scopes, ['read']);
  assert.equal(entry.credentials.accountID, 'account');
  assert.equal(entry.credentials.expiresAt, '2023-11-14T22:13:20.000Z');
  const camel = oauth.parseOAuthCredentialText('{"accessToken":"access","refreshToken":"refresh","clientID":"client","tokenType":"bearer"}').entry;
  assert.equal(camel.credentials.clientID, 'client');
  assert.equal(camel.credentials.tokenType, 'bearer');
});

test('OAuth import rejects malformed or tokenless JSON and nonstring tokens without throwing', () => {
  for (const value of ['{', '{}', '{"access_token":42}', '{"refresh_token":{}}', '{"tokens":null}', '{"access_token":"   "}', 'a|b|c', 'a|b c', 'a|']) {
    assert.ok(oauth.parseOAuthCredentialText(value).error, value);
  }
  assert.equal(oauth.parseOAuthCredentialText('{"access_token":"access","email":{}}').entry.name, undefined);
});

test('Antigravity composite, expiry variants and HTTP-safe stable IDs use existing normalization', () => {
  const first = oauth.parseOAuthCredentialText('refresh|project').entry;
  assert.equal(first.projectId, 'project');
  assert.equal(first.credentials.refreshToken, 'refresh');
  assert.notEqual(first.id, oauth.newOAuthEntryID());
  assert.match(first.id, /^oauth-/);
  for (const input of [1700000000, 1700000000000, '1700000000', '2023-11-14T22:13:20Z']) {
    assert.equal(oauth.normalizeExpiresAt(input), '2023-11-14T22:13:20.000Z');
  }
  for (const input of [null, '', {}, NaN, 'invalid']) assert.equal(oauth.normalizeExpiresAt(input), undefined);
});

test('first append migrates legacy auth.json with sentinel ID; duplicates preserve original inputs', () => {
  const legacy = JSON.stringify({ tokens: { access_token: 'legacy-access', refresh_token: 'legacy-refresh' } });
  const result = oauth.appendOAuthEntry([], legacy, raw);
  assert.equal(result.status, 'added');
  assert.equal(result.migratedLegacy, true);
  assert.equal(result.entries[0].id, '__oauth__');
  assert.equal(result.entries[1].name, 'account-fixture');
  const before = structuredClone(result.entries);
  assert.equal(oauth.appendOAuthEntry(result.entries, undefined, raw).status, 'duplicate');
  assert.deepEqual(result.entries, before);
  assert.equal(oauth.appendOAuthEntry([], raw, raw).status, 'duplicate');
});

test('credential JSON copy and re-import preserve every authentication field; submit preserves ID, name and ProjectID', () => {
  const entry = oauth.parseOAuthCredentialText(raw).entry;
  entry.credentials.accountID = 'account';
  entry.credentials.clientID = 'client';
  entry.credentials.scopes = ['scope'];
  entry.credentials.tokenType = 'bearer';
  const copied = JSON.parse(oauth.oauthEntryCredentialJSON(entry));
  assert.equal(copied.id, undefined);
  assert.equal(copied.project_id, 'project-fixture');
  const again = oauth.parseOAuthCredentialText(JSON.stringify(copied)).entry;
  assert.deepEqual(again.credentials, entry.credentials);
  const normalized = oauth.normalizeOAuthEntries([entry]);
  assert.deepEqual(normalized, [entry]);
  assert.notEqual(normalized[0], entry);
  assert.notEqual(normalized[0].credentials, entry.credentials);
});

test('submit validation rejects duplicate/blank IDs, missing credentials and malformed metadata without dropping entries', () => {
  const entry = oauth.parseOAuthCredentialText(raw).entry;
  for (const values of [[entry, entry], [{ ...entry, id: '' }], [{ ...entry, credentials: {} }], [{ ...entry, projectId: 1 }], [{ ...entry, credentials: { accessToken: 1 } }]]) {
    assert.throws(() => oauth.normalizeOAuthEntries(values), /credentialsInvalid/);
  }
  assert.deepEqual(oauth.normalizeOAuthEntries([]), []);
  assert.equal(oauth.normalizeOAuthEntries(undefined), undefined);
});

test('GraphQL projection preserves authentication fields and local import/display metadata without mutating drafts', () => {
  const entry = oauth.parseOAuthCredentialText(JSON.stringify({ tokens: { access_token: 'fixture-access', refresh_token: 'fixture-refresh', account_id: 'fixture-account', client_id: 'fixture-client', expires_at: 1700000000, token_type: 'Bearer', scopes: ['read'] }, project_id: 'fixture-project' })).entry;
  entry.previewLabel = 'local-only';
  entry.credentials.account_id = 'local-snake-alias';
  const original = { name: 'fixture-channel', credentials: { apiKeys: ['fixture-key'], managementApiKey: 'fixture-management', oauth: entry.credentials, oauths: [entry] } };
  const before = structuredClone(original);
  const mapped = oauth.toChannelOAuthInput(original);
  const supported = { accessToken: 'fixture-access', refreshToken: 'fixture-refresh', clientID: 'fixture-client', expiresAt: '2023-11-14T22:13:20.000Z', tokenType: 'Bearer', scopes: ['read'] };
  assert.deepEqual(mapped.credentials.oauth, supported);
  assert.deepEqual(mapped.credentials.oauths, [{ id: entry.id, name: 'fixture-account', projectId: 'fixture-project', credentials: supported }]);
  assert.deepEqual(mapped.credentials.apiKeys, before.credentials.apiKeys);
  assert.equal(mapped.credentials.managementApiKey, before.credentials.managementApiKey);
  assert.deepEqual(original, before);
  assert.notEqual(mapped, original);
  assert.notEqual(mapped.credentials, original.credentials);
  assert.notEqual(mapped.credentials.oauths[0], entry);
  assert.equal(oauth.normalizeOAuthEntries([entry])[0].credentials.accountID, 'fixture-account');
  assert.equal(JSON.parse(oauth.oauthEntryCredentialJSON(entry)).account_id, 'fixture-account');
  assert.equal(entry.name, 'fixture-account');
});

test('GraphQL projection preserves absent, undefined, null and empty OAuth fields exactly', () => {
  for (const input of [{}, { credentials: undefined }, { credentials: null }, { credentials: {} }, { credentials: { oauth: undefined, oauths: undefined } }, { credentials: { oauth: null, oauths: null } }, { credentials: { oauth: {}, oauths: [] } }, { credentials: { oauths: [{ id: 'fixture', name: '', projectId: null, credentials: { accessToken: '', refreshToken: null, clientID: undefined, expiresAt: null, tokenType: '', scopes: [] } }, { id: 'null', credentials: null }, { id: 'absent' }] } }]) {
    const before = structuredClone(input);
    assert.deepEqual(oauth.toChannelOAuthInput(input), before);
    assert.deepEqual(input, before);
  }
  const ordinary = { credentials: { apiKeys: [], managementApiKey: '' } };
  assert.equal(oauth.toChannelOAuthInput(ordinary), ordinary);
});

test('third-party submit removes inherited official fields and keeps keyless relay fields without mutation', () => {
  const original = { apiKeys: [], isOAuth: true, oauth: { accessToken: 'legacy' }, oauths: [oauth.parseOAuthCredentialText(raw).entry], managementApiKey: 'fixture-management' };
  assert.deepEqual(oauth.withoutOAuthSubscriptions(original), { apiKeys: [], managementApiKey: 'fixture-management' });
  assert.equal(original.oauths.length, 1);
});
