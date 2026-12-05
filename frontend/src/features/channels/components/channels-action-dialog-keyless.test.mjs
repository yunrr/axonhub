// 职责: 验证渠道弹窗提交时对非 anthropic_gcp 渠道空白 GCP 凭证的剥离与已有凭证保留语义。
// 关联文件:
//   frontend/src/features/channels/components/channels-action-dialog.tsx
//   frontend/src/features/channels/data/schema.ts
//   frontend/src/features/channels/utils/merge.ts
//   frontend/src/features/channels/data/vertex-service-account.ts
// 遵循的 Rules:
//   .agents/rules/frontend-general.md
// 注意事项:
//   直接从真实源码通过 TypeScript AST 提取并转译辅助函数与 onSubmit 提交路径，不挂载完整 React 组件树。
//   测试同时约束 anthropic_gcp 保留 GCP 对象且不绕过 schema 校验。
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import test from 'node:test';
import { registerHooks } from 'node:module';
import ts from 'typescript';
import { loadChannelSchema } from '../data/load-channel-schema.mjs';

const oauthURL = new URL('../data/oauth-entries.ts', import.meta.url).href;
await loadChannelSchema();
const oauthResolve = registerHooks({ resolve(specifier, context, next) {
  return context.parentURL === oauthURL && specifier === './schema'
    ? { url: new URL('../data/schema.ts', import.meta.url).href, shortCircuit: true } : next(specifier, context);
} });
await import(oauthURL);
oauthResolve.deregister();

const dialogSource = readFileSync(new URL('./channels-action-dialog.tsx', import.meta.url), 'utf8');
const dialogAst = ts.createSourceFile('channels-action-dialog.tsx', dialogSource, ts.ScriptTarget.Latest, true, ts.ScriptKind.TSX);

function findTopLevelFunction(name) {
  return dialogAst.statements.find((node) => ts.isFunctionDeclaration(node) && node.name?.text === name);
}

function findOnSubmitInitializer() {
  let initializer = null;
  function visit(node) {
    if (initializer) return;
    if (ts.isVariableDeclaration(node) && ts.isIdentifier(node.name) && node.name.text === 'onSubmit' && node.initializer) {
      initializer = node.initializer;
      return;
    }
    ts.forEachChild(node, visit);
  }
  visit(dialogAst);
  return initializer;
}

function loadTsModule(sourceText) {
  const { outputText } = ts.transpileModule(sourceText, {
    compilerOptions: { module: ts.ModuleKind.ESNext, target: ts.ScriptTarget.ES2023 },
  });
  return import(`data:text/javascript;base64,${Buffer.from(outputText).toString('base64')}`);
}

let normalizationModule;
async function loadNormalizationHelper() {
  if (normalizationModule) return normalizationModule;
  const helperNode = findTopLevelFunction('normalizeSubmitCredentials');
  assert.ok(helperNode, 'normalizeSubmitCredentials helper must be declared in channels-action-dialog.tsx');
  normalizationModule = await loadTsModule(`export ${helperNode.getText(dialogAst).replace(/^export\s+/, '')}`);
  return normalizationModule;
}

let submitFactoryModule;
async function loadSubmitRunnerFactory() {
  if (submitFactoryModule) return submitFactoryModule;

  const helperNames = [
    'parseRetryableStatusCodesInput',
    'parseRetryableErrorPatternsInput',
    'parseMaxSingleChannelRetriesInput',
    'parseResponseTimeoutSeconds',
    'quotaRoutingModeSettingsPatch',
    'baseURLMatchesResponsesTransport',
    'getResponsesTransportBaseURLError',
    'isClaudeCodeOAuthCredential',
    'parseOauthToken',
    'getFetchModelsApiKey',
    'getThirdPartySubmitCredentials',
    'getThirdPartyCredentialError',
  ];
  const helperNodes = helperNames.map((name) => {
    const node = findTopLevelFunction(name);
    assert.ok(node, `helper ${name} must exist in channels-action-dialog.tsx`);
    return node;
  });

  const optionalNormalizeNode = findTopLevelFunction('normalizeSubmitCredentials');
  if (optionalNormalizeNode) {
    helperNodes.push(optionalNormalizeNode);
  }

  const onSubmitNode = findOnSubmitInitializer();
  assert.ok(onSubmitNode, 'onSubmit handler must exist inside ChannelsActionDialog');

  const vertexUrl = new URL('../data/vertex-service-account.ts', import.meta.url).href;
  const mergeUrl = new URL('../utils/merge.ts', import.meta.url).href;

  const moduleSource = [
    `import { normalizeOAuthEntries, withoutOAuthSubscriptions } from '${oauthURL}';`,
    `import { toVertexServiceAccountInputs } from '${vertexUrl}';`,
    `import { mergeChannelSettingsForUpdate } from '${mergeUrl}';`,
    ...helperNodes.map((node) => node.getText(dialogAst).replace(/^export\s+/, '')),
    `export function createOnSubmitRunner(deps) {`,
    `  const {`,
    `    selectedFetchedModels = [],`,
    `    toast,`,
    `    t = (key) => key,`,
    `    retryableStatusCodesText = '',`,
    `    retryableErrorPatternsText = '',`,
    `    maxSingleChannelRetriesText = '',`,
    `    responseTimeoutMode = 'INHERIT',`,
    `    streamFirstEventTimeoutText = '',`,
    `    nonStreamResponseTimeoutText = '',`,
    `    selectedApiFormat = 'openai/chat_completions',`,
    `    derivedChannelType = 'openai',`,
    `    realtimeForSelection = () => undefined,`,
    `    getChannelBaseURLInputValue = (_format, baseURL) => baseURL ?? '',`,
    `    realtimeHost = undefined,`,
    `    realtimeTimeout = '',`,
    `    realtimeClientEventsPerSecond = '',`,
    `    isEdit = false,`,
    `    isDuplicate = false,`,
    `    currentRow = undefined,`,
    `    duplicateFromRow = undefined,`,
    `    initialRow = undefined,`,
    `    authMode = 'official',`,
    `    isCodexType = false,`,
    `    isClaudeCodeType = false,`,
    `    isXAISubscriptionType = false,`,
    `    selectedType = undefined,`,
    `    getDefaultBaseURL = () => '',`,
    `    OPENAI_RESPONSES = 'openai/responses',`,
    `    responsesTransport = 'http',`,
    `    buildCodexResponsesEndpoints = () => [],`,
    `    codexResponsesWebSocket = false,`,
    `    preferResponsesWebSocket = undefined,`,
    `    translateLegacyCodexModelProtocols = () => undefined,`,
    `    passThroughUserAgent = null,`,
    `    passThroughBody = null,`,
    `    apiKeyStrategy = 'sticky',`,
    `    apiKeyRoundRobinSwitchAfter = 1,`,
    `    quotaRoutingMode = 'INHERIT',`,
    `    getModelProtocolsForApiFormat = () => undefined,`,
    `    withoutRealtimeModelProtocols = (v) => v,`,
    `    isOAuthChannel = false,`,
    `    keepSavedClaudeOAuth = false,`,
    `    supportedModels = ['gpt-4o'],`,
    `    manualModels = [],`,
    `    proxyType = 'environment',`,
    `    ProxyType = { DISABLED: 'disabled', ENVIRONMENT: 'environment', URL: 'url' },`,
    `    proxyUrl = '',`,
    `    proxyUsername = '',`,
    `    proxyPassword = '',`,
    `    hasSystemScope = () => false,`,
    `    proxyPresets = [],`,
    `    saveProxyPreset = { mutate: () => {} },`,
    `    setSupportedModels = () => {},`,
    `    setManualModels = () => {},`,
    `    onOpenChange = () => {},`,
    `    form,`,
    `    updateChannelSettings,`,
    `    duplicateChannel,`,
    `    createChannel,`,
    `  } = deps;`,
    `  const onSubmit = ${onSubmitNode.getText(dialogAst)};`,
    `  return onSubmit;`,
    `}`,
  ].join('\n');

  submitFactoryModule = await loadTsModule(moduleSource);
  return submitFactoryModule;
}

function makeSubmitHarness(overrides = {}) {
  const captured = {
    create: [],
    duplicate: [],
    edit: [],
    formErrors: [],
    toastErrors: [],
    toastSuccesses: [],
    closed: false,
  };

  return {
    captured,
    async run(values) {
      const { createOnSubmitRunner } = await loadSubmitRunnerFactory();
      const onSubmit = createOnSubmitRunner({
        toast: {
          error: (msg) => captured.toastErrors.push(msg),
          success: (msg) => captured.toastSuccesses.push(msg),
        },
        form: {
          formState: { dirtyFields: {} },
          setError: (field, err) => captured.formErrors.push({ field, err }),
          reset: () => {},
        },
        createChannel: {
          mutateAsync: async (input) => {
            captured.create.push(input);
          },
        },
        duplicateChannel: {
          mutateAsync: async (payload) => {
            captured.duplicate.push(payload);
          },
        },
        updateChannelSettings: {
          mutateAsync: async (payload) => {
            captured.edit.push(payload);
          },
        },
        onOpenChange: (open) => {
          if (!open) captured.closed = true;
        },
        ...overrides,
      });
      await onSubmit(values);
      return captured;
    },
  };
}

for (const mode of ['create', 'edit', 'duplicate']) {
  test(`Claude third-party keyless ${mode} executes production submit and preserves relay URL`, async () => {
    const row = { id: 'claude-fixture', type: 'claudecode', settings: {} };
    const harness = makeSubmitHarness({
      derivedChannelType: 'claudecode', selectedType: 'claudecode', isClaudeCodeType: true,
      authMode: 'third-party', selectedApiFormat: 'anthropic/messages',
      isEdit: mode === 'edit', currentRow: mode === 'edit' ? row : undefined,
      isDuplicate: mode === 'duplicate', duplicateFromRow: mode === 'duplicate' ? row : undefined,
    });
    const result = await harness.run(baseValues({ type: 'claudecode', credentials: { apiKeys: [' ', ''] } }));
    assert.deepEqual(result.formErrors, []);
    assert.deepEqual(result.toastErrors, []);
    const calls = mode === 'edit' ? result.edit : mode === 'duplicate' ? result.duplicate : result.create;
    assert.equal(calls.length, 1);
    const input = calls[0].input ?? calls[0];
    assert.equal(input.baseURL, 'https://api.example.test/v1');
    assert.equal(input.type, 'claudecode');
    if (mode === 'edit') assert.equal(input.credentials, undefined);
    else assert.deepEqual(input.credentials.apiKeys, []);
    assert.equal(result.closed, true);
  });
}

test('Claude third-party submit rejects OAuth JSON and OAuth tokens in the plain-key field', async () => {
  for (const key of ['{"access_token":"synthetic"}', 'sk-ant-oat-synthetic']) {
    const harness = makeSubmitHarness({ derivedChannelType: 'claudecode', isClaudeCodeType: true, authMode: 'third-party' });
    const result = await harness.run(baseValues({ type: 'claudecode', credentials: { apiKeys: [key] } }));
    assert.equal(result.create.length, 0);
    assert.equal(result.formErrors[0].field, 'credentials.apiKeys');
    assert.equal(result.closed, false);
  }
});

function baseValues(overrides = {}) {
  return {
    type: 'openai',
    baseURL: 'https://api.example.test/v1',
    name: 'Keyless Channel',
    policies: { stream: 'unlimited' },
    supportedModels: ['gpt-4o'],
    autoSyncSupportedModels: false,
    autoSyncModelPattern: '',
    defaultTestModel: 'gpt-4o',
    tags: [],
    remark: '',
    settings: undefined,
    credentials: {
      apiKeys: [],
      vertexApiKeys: [],
      vertexServiceAccounts: [],
      managementApiKey: undefined,
      gcp: {
        region: '',
        projectID: '',
        jsonData: '',
      },
    },
    ...overrides,
  };
}

test('normalizeSubmitCredentials handles absent, empty, whitespace, partial, populated, and anthropic_gcp without mutating input', async () => {
  const { normalizeSubmitCredentials } = await loadNormalizationHelper();

  assert.equal(normalizeSubmitCredentials(undefined, 'openai'), undefined);
  assert.equal(normalizeSubmitCredentials(null, 'openai'), null);

  // Empty object and absent gcp keep exact shape and identity.
  const emptyObj = Object.freeze({});
  assert.equal(normalizeSubmitCredentials(emptyObj, 'openai'), emptyObj);
  assert.equal('gcp' in normalizeSubmitCredentials(emptyObj, 'openai'), false);

  const absentGcp = Object.freeze({ apiKeys: Object.freeze(['sk-test']), managementApiKey: 'mgmt-1' });
  const absentResult = normalizeSubmitCredentials(absentGcp, 'openai');
  assert.equal(absentResult, absentGcp);
  assert.equal('gcp' in absentResult, false);

  // Empty, null, undefined, empty-string, and whitespace-only gcp are omitted for non-GCP channels.
  const blankVariants = [
    undefined,
    null,
    Object.freeze({}),
    Object.freeze({ region: '', projectID: '', jsonData: '' }),
    Object.freeze({ region: '   ', projectID: '\t', jsonData: '\r\n ' }),
    Object.freeze({ region: null, projectID: undefined, jsonData: '  ' }),
  ];

  for (const gcp of blankVariants) {
    const apiKeys = Object.freeze(['sk-1']);
    const oauths = Object.freeze([{ id: 'sub-1', name: 'Sub 1' }]);
    const oauth = Object.freeze({ accessToken: 'tok' });
    const vertexApiKeys = Object.freeze([{ projectID: 'p', apiKey: 'k', region: 'global' }]);
    const vertexServiceAccounts = Object.freeze([{ projectID: 'p', region: 'global', jsonData: '{}' }]);
    const input = Object.freeze({
      apiKey: 'oauth-json',
      apiKeys,
      isOAuth: false,
      oauth,
      oauths,
      managementApiKey: 'mgmt-key',
      vertexApiKeys,
      vertexServiceAccounts,
      gcp,
    });

    const normalized = normalizeSubmitCredentials(input, 'openai');
    assert.equal('gcp' in normalized, false, `blank gcp (${JSON.stringify(gcp)}) must be omitted`);
    assert.equal(normalized.apiKey, 'oauth-json');
    assert.equal(normalized.apiKeys, apiKeys, 'apiKeys array reference must be preserved');
    assert.equal(normalized.isOAuth, false);
    assert.equal(normalized.oauth, oauth, 'oauth reference must be preserved');
    assert.equal(normalized.oauths, oauths, 'oauths reference must be preserved');
    assert.equal(normalized.managementApiKey, 'mgmt-key');
    assert.equal(normalized.vertexApiKeys, vertexApiKeys, 'vertexApiKeys reference must be preserved');
    assert.equal(normalized.vertexServiceAccounts, vertexServiceAccounts, 'vertexServiceAccounts reference must be preserved');
    assert.equal('gcp' in input, true, 'original input must not be mutated');
    assert.equal(input.gcp, gcp, 'original gcp property must remain intact');
  }

  // Partially populated and fully populated GCP values are preserved on non-GCP channels too.
  for (const partialGcp of [
    Object.freeze({ region: 'us-east5', projectID: '', jsonData: '' }),
    Object.freeze({ region: '', projectID: 'proj-1', jsonData: '' }),
    Object.freeze({ region: '', projectID: '', jsonData: '{"type":"service_account"}' }),
    Object.freeze({ region: 'us-east5', projectID: 'proj-1', jsonData: '{"type":"service_account"}' }),
  ]) {
    const input = Object.freeze({ apiKeys: [], gcp: partialGcp });
    const normalized = normalizeSubmitCredentials(input, 'openai');
    assert.equal(normalized, input, 'populated/partial gcp must remain intact');
    assert.deepEqual(normalized.gcp, partialGcp);
  }

  // anthropic_gcp retains its GCP object even when blank so schema validation stays active.
  for (const gcp of [
    Object.freeze({ region: '', projectID: '', jsonData: '' }),
    Object.freeze({ region: '  ', projectID: '', jsonData: '' }),
    Object.freeze({}),
    Object.freeze({ region: 'us-east5', projectID: 'proj-1', jsonData: '{"type":"service_account"}' }),
  ]) {
    const input = Object.freeze({ gcp });
    const normalized = normalizeSubmitCredentials(input, 'anthropic_gcp');
    assert.equal(normalized, input, 'anthropic_gcp must retain its gcp object unchanged');
    assert.equal(normalized.gcp, gcp);
  }
});

test('onSubmit omits blank gcp on create for keyless and keyed ordinary channels without mutating form values', async () => {
  const keylessValues = baseValues();
  const originalGcp = keylessValues.credentials.gcp;
  const keylessHarness = makeSubmitHarness({ derivedChannelType: 'openai' });
  const keylessCaptured = await keylessHarness.run(keylessValues);

  assert.equal(keylessCaptured.toastErrors.length, 0, JSON.stringify(keylessCaptured.toastErrors));
  assert.equal(keylessCaptured.create.length, 1);
  assert.equal('gcp' in keylessCaptured.create[0].credentials, false, 'create keyless payload must omit blank gcp');
  assert.deepEqual(keylessCaptured.create[0].credentials.apiKeys, []);
  assert.equal(keylessValues.credentials.gcp, originalGcp, 'form values.credentials.gcp must not be mutated');
  assert.deepEqual(originalGcp, { region: '', projectID: '', jsonData: '' });

  const keyedValues = baseValues({
    credentials: {
      apiKeys: ['sk-plain-1'],
      vertexApiKeys: [],
      vertexServiceAccounts: [],
      gcp: { region: '  ', projectID: '\t', jsonData: '' },
    },
  });
  const keyedHarness = makeSubmitHarness({ derivedChannelType: 'openai' });
  const keyedCaptured = await keyedHarness.run(keyedValues);

  assert.equal(keyedCaptured.create.length, 1);
  assert.equal('gcp' in keyedCaptured.create[0].credentials, false, 'create keyed payload must omit whitespace gcp');
  assert.deepEqual(keyedCaptured.create[0].credentials.apiKeys, ['sk-plain-1']);
});

test('onSubmit omits blank gcp on duplicate while preserving duplicate source and unrelated credentials', async () => {
  const sourceRow = Object.freeze({
    id: 'gid://axonhub/Channel/42',
    type: 'openai',
    baseURL: 'https://api.example.test/v1',
    name: 'Source Channel',
    credentials: Object.freeze({
      apiKeys: Object.freeze([]),
      gcp: Object.freeze({ region: '', projectID: '', jsonData: '' }),
    }),
    endpoints: [],
    settings: undefined,
  });

  const duplicateValues = baseValues({ name: 'Source Channel (1)' });
  const harness = makeSubmitHarness({
    isEdit: false,
    isDuplicate: true,
    duplicateFromRow: sourceRow,
    initialRow: sourceRow,
    derivedChannelType: 'openai',
  });
  const captured = await harness.run(duplicateValues);

  assert.equal(captured.duplicate.length, 1);
  assert.equal(captured.duplicate[0].sourceID, 'gid://axonhub/Channel/42');
  assert.equal('gcp' in captured.duplicate[0].input.credentials, false, 'duplicate payload must omit blank gcp');
  assert.deepEqual(sourceRow.credentials.gcp, { region: '', projectID: '', jsonData: '' });
});

test('onSubmit omits blank gcp on edit when credentials are submitted, preserves edit keyless omission, and keeps non-empty/partial gcp', async () => {
  const currentRow = Object.freeze({
    id: 'gid://axonhub/Channel/7',
    type: 'openai',
    baseURL: 'https://api.example.test/v1',
    name: 'Existing OpenAI',
    credentials: Object.freeze({
      apiKeys: Object.freeze(['sk-existing']),
      gcp: Object.freeze({ region: '', projectID: '', jsonData: '' }),
    }),
    endpoints: [],
    settings: undefined,
  });

  // Edit with API key + blank gcp: credentials are sent and gcp must be omitted.
  const editKeyedHarness = makeSubmitHarness({
    isEdit: true,
    currentRow,
    initialRow: currentRow,
    derivedChannelType: 'openai',
  });
  const editKeyedCaptured = await editKeyedHarness.run(
    baseValues({
      credentials: {
        apiKeys: ['sk-updated'],
        vertexApiKeys: [],
        vertexServiceAccounts: [],
        gcp: { region: '', projectID: '', jsonData: '' },
      },
    })
  );
  assert.equal(editKeyedCaptured.edit.length, 1);
  assert.ok(editKeyedCaptured.edit[0].input.credentials, 'keyed edit must still submit credentials');
  assert.equal('gcp' in editKeyedCaptured.edit[0].input.credentials, false, 'keyed edit must omit blank gcp');
  assert.deepEqual(editKeyedCaptured.edit[0].input.credentials.apiKeys, ['sk-updated']);

  // Edit keyless with blank gcp: keeps existing edit semantics (deletes updateInput.credentials).
  const editKeylessHarness = makeSubmitHarness({
    isEdit: true,
    currentRow,
    initialRow: currentRow,
    derivedChannelType: 'openai',
  });
  const editKeylessCaptured = await editKeylessHarness.run(baseValues());
  assert.equal(editKeylessCaptured.edit.length, 1);
  assert.equal(editKeylessCaptured.edit[0].input.credentials, undefined, 'keyless edit keeps omitting credentials when unchanged/empty');

  // Edit with API key + partial gcp: preserves partial gcp.
  const editPartialGcpHarness = makeSubmitHarness({
    isEdit: true,
    currentRow,
    initialRow: currentRow,
    derivedChannelType: 'openai',
  });
  const editPartialGcpCaptured = await editPartialGcpHarness.run(
    baseValues({
      credentials: {
        apiKeys: ['sk-updated'],
        vertexApiKeys: [],
        vertexServiceAccounts: [],
        gcp: { region: 'us-east5', projectID: '', jsonData: '' },
      },
    })
  );
  assert.equal(editPartialGcpCaptured.edit.length, 1);
  assert.deepEqual(editPartialGcpCaptured.edit[0].input.credentials.gcp, {
    region: 'us-east5',
    projectID: '',
    jsonData: '',
  });
});

test('onSubmit preserves partial gcp on normal non-OAuth edit when partial gcp is the only credential', async () => {
  const currentRow = Object.freeze({
    id: 'gid://axonhub/Channel/17',
    type: 'openai',
    baseURL: 'https://api.example.test/v1',
    name: 'Keyless Partial GCP OpenAI',
    credentials: Object.freeze({
      apiKeys: Object.freeze([]),
      gcp: Object.freeze({ region: '', projectID: '', jsonData: '' }),
    }),
    endpoints: [],
    settings: undefined,
  });

  for (const partialGcp of [
    { region: 'us-east5', projectID: '', jsonData: '' },
    { region: '', projectID: 'proj-only', jsonData: '' },
    { region: '', projectID: '', jsonData: '{"type":"service_account"}' },
  ]) {
    const harness = makeSubmitHarness({
      isEdit: true,
      currentRow,
      initialRow: currentRow,
      derivedChannelType: 'openai',
      isOAuthChannel: false,
    });
    const captured = await harness.run(
      baseValues({
        credentials: {
          apiKey: undefined,
          apiKeys: [],
          oauths: undefined,
          managementApiKey: undefined,
          vertexApiKeys: [],
          vertexServiceAccounts: [],
          gcp: partialGcp,
        },
      })
    );

    assert.equal(captured.toastErrors.length, 0, JSON.stringify(captured.toastErrors));
    assert.equal(captured.edit.length, 1);
    assert.ok(
      captured.edit[0].input.credentials,
      `edit must retain credentials when partial gcp (${JSON.stringify(partialGcp)}) is the only credential`
    );
    assert.deepEqual(captured.edit[0].input.credentials.gcp, partialGcp);
  }

  // Whitespace-only gcp with no other credentials still omits updateInput.credentials on edit.
  const blankEditHarness = makeSubmitHarness({
    isEdit: true,
    currentRow,
    initialRow: currentRow,
    derivedChannelType: 'openai',
    isOAuthChannel: false,
  });
  const blankEditCaptured = await blankEditHarness.run(
    baseValues({
      credentials: {
        apiKey: undefined,
        apiKeys: [],
        oauths: undefined,
        managementApiKey: undefined,
        vertexApiKeys: [],
        vertexServiceAccounts: [],
        gcp: { region: '  ', projectID: '\t', jsonData: '\r\n ' },
      },
    })
  );
  assert.equal(blankEditCaptured.edit.length, 1);
  assert.equal(blankEditCaptured.edit[0].input.credentials, undefined, 'whitespace-only gcp must still omit edit credentials');
});

test('onSubmit preserves Codex third-party, Vertex, ZenMux managementApiKey, and anthropic_gcp semantics while stripping blank gcp', async () => {
  // Third-party keyless Codex strips both inherited OAuth apiKey and blank gcp.
  const codexHarness = makeSubmitHarness({
    derivedChannelType: 'codex',
    isCodexType: true,
    authMode: 'third-party',
    selectedApiFormat: 'openai/responses',
  });
  const codexCaptured = await codexHarness.run(
    baseValues({
      type: 'codex',
      baseURL: 'https://relay.example.test/v1',
      credentials: {
        apiKey: JSON.stringify({ access_token: 'oauth-access', refresh_token: 'oauth-refresh' }),
        apiKeys: [],
        vertexApiKeys: [],
        vertexServiceAccounts: [],
        gcp: { region: '', projectID: '', jsonData: '' },
      },
    })
  );
  assert.equal(codexCaptured.create.length, 1);
  assert.equal('gcp' in codexCaptured.create[0].credentials, false);
  assert.equal('apiKey' in codexCaptured.create[0].credentials, false);

  // Vertex strips blank gcp and preserves vertexApiKeys.
  const vertexHarness = makeSubmitHarness({
    derivedChannelType: 'gemini_vertex',
    selectedApiFormat: 'gemini/contents',
  });
  const vertexCaptured = await vertexHarness.run(
    baseValues({
      type: 'gemini_vertex',
      baseURL: 'https://aiplatform.googleapis.com/v1',
      credentials: {
        apiKeys: [],
        vertexApiKeys: [{ projectID: 'proj-1', apiKey: 'AQ.vertex-1', region: 'global' }],
        vertexServiceAccounts: [],
        gcp: { region: '', projectID: '', jsonData: '' },
      },
    })
  );
  assert.equal(vertexCaptured.create.length, 1);
  assert.equal('gcp' in vertexCaptured.create[0].credentials, false);
  assert.deepEqual(vertexCaptured.create[0].credentials.vertexApiKeys, [
    { projectID: 'proj-1', apiKey: 'AQ.vertex-1', region: 'global' },
  ]);

  // ZenMux edit preserves managementApiKey while omitting blank gcp.
  const zenmuxRow = { id: 'gid://axonhub/Channel/9', type: 'zenmux', baseURL: 'https://zenmux.example.test/v1', name: 'ZenMux', endpoints: [] };
  const zenmuxHarness = makeSubmitHarness({
    isEdit: true,
    currentRow: zenmuxRow,
    initialRow: zenmuxRow,
    derivedChannelType: 'zenmux',
  });
  const zenmuxCaptured = await zenmuxHarness.run(
    baseValues({
      type: 'zenmux',
      credentials: {
        apiKeys: [],
        managementApiKey: 'mgmt-secret',
        vertexApiKeys: [],
        vertexServiceAccounts: [],
        gcp: { region: '', projectID: '', jsonData: '' },
      },
    })
  );
  assert.equal(zenmuxCaptured.edit.length, 1);
  assert.equal('gcp' in zenmuxCaptured.edit[0].input.credentials, false);
  assert.equal(zenmuxCaptured.edit[0].input.credentials.managementApiKey, 'mgmt-secret');

  // anthropic_gcp retains its gcp object on create and edit.
  const gcpPayload = { region: 'us-east5', projectID: 'claude-proj', jsonData: '{"type":"service_account"}' };
  const gcpCreateHarness = makeSubmitHarness({
    derivedChannelType: 'anthropic_gcp',
    selectedApiFormat: 'anthropic/messages',
  });
  const gcpCreateCaptured = await gcpCreateHarness.run(
    baseValues({
      type: 'anthropic_gcp',
      baseURL: 'https://us-east5-aiplatform.googleapis.com/v1',
      credentials: {
        apiKeys: [],
        vertexApiKeys: [],
        vertexServiceAccounts: [],
        gcp: gcpPayload,
      },
    })
  );
  assert.equal(gcpCreateCaptured.create.length, 1);
  assert.deepEqual(gcpCreateCaptured.create[0].credentials.gcp, gcpPayload);

  const gcpRow = { id: 'gid://axonhub/Channel/11', type: 'anthropic_gcp', baseURL: 'https://us-east5-aiplatform.googleapis.com/v1', name: 'Anthropic GCP', endpoints: [] };
  const gcpEditHarness = makeSubmitHarness({
    isEdit: true,
    currentRow: gcpRow,
    initialRow: gcpRow,
    derivedChannelType: 'anthropic_gcp',
    selectedApiFormat: 'anthropic/messages',
  });
  const gcpEditCaptured = await gcpEditHarness.run(
    baseValues({
      type: 'anthropic_gcp',
      baseURL: 'https://us-east5-aiplatform.googleapis.com/v1',
      credentials: {
        apiKeys: [],
        vertexApiKeys: [],
        vertexServiceAccounts: [],
        gcp: gcpPayload,
      },
    })
  );
  assert.equal(gcpEditCaptured.edit.length, 1);
  assert.deepEqual(gcpEditCaptured.edit[0].input.credentials.gcp, gcpPayload);
});

test('anthropic_gcp schema validation still rejects blank GCP credentials on create and edit', async () => {
  const { createChannelInputSchema, updateChannelInputSchema } = await loadChannelSchema();
  const base = {
    type: 'anthropic_gcp',
    name: 'Anthropic GCP',
    baseURL: 'https://us-east5-aiplatform.googleapis.com/v1',
    supportedModels: ['claude-sonnet-4-5'],
    defaultTestModel: 'claude-sonnet-4-5',
    credentials: {
      gcp: { region: '', projectID: '', jsonData: '' },
    },
  };

  assert.equal(createChannelInputSchema.safeParse(base).success, false, 'create schema must reject blank anthropic_gcp');
  assert.equal(updateChannelInputSchema.safeParse(base).success, false, 'update schema must reject blank anthropic_gcp');
});

for (const mode of ['create', 'edit', 'duplicate']) {
  test(`named OAuth ${mode} executes production submit and retains stable identity and all metadata`, async () => {
    const entry = { id: 'oauth-fixture', name: 'Named fixture', projectId: 'project-fixture', credentials: { accessToken: 'access-fixture', refreshToken: 'refresh-fixture', accountID: 'account-fixture' } };
    const row = { id: 'channel-fixture', type: 'codex', settings: {} };
    const harness = makeSubmitHarness({
      derivedChannelType: 'codex', selectedType: 'codex', isCodexType: true,
      authMode: 'official', selectedApiFormat: 'openai/responses',
      isEdit: mode === 'edit', currentRow: mode === 'edit' ? row : undefined,
      isDuplicate: mode === 'duplicate', duplicateFromRow: mode === 'duplicate' ? row : undefined,
    });
    const result = await harness.run(baseValues({ type: 'codex', credentials: { oauths: [entry], apiKeys: [] } }));
    const calls = mode === 'edit' ? result.edit : mode === 'duplicate' ? result.duplicate : result.create;
    assert.equal(calls.length, 1);
    assert.deepEqual((calls[0].input ?? calls[0]).credentials.oauths, [entry]);
    assert.equal(result.closed, true);
  });
}

test('Claude named OAuth additions are dirty credentials and reach production edit payload instead of being omitted', async () => {
  let binding;
  const visit = (node) => {
    if (ts.isVariableDeclaration(node) && node.name.getText(dialogAst) === 'keepSavedClaudeOAuth') binding = node.initializer;
    ts.forEachChild(node, visit);
  };
  visit(dialogAst);
  const official = findTopLevelFunction('isOfficialClaudeCodeChannel').getText(dialogAst);
  const module = await loadTsModule(`${findTopLevelFunction('isClaudeCodeOAuthCredential').getText(dialogAst)}\n${official}\nexport function keep(deps) { const { isEdit, currentRow, authMode, dirtyFields } = deps; return ${binding.getText(dialogAst)}; }`);
  const entry = { id: 'oauth-claude', name: 'Claude', credentials: { accessToken: 'access' } };
  const row = { id: 'channel-fixture', type: 'claudecode', credentials: { oauths: [entry] }, settings: {} };
  const deps = { isEdit: true, currentRow: row, authMode: 'official', dirtyFields: {} };
  assert.equal(module.keep(deps), true);
  const keepSavedClaudeOAuth = module.keep({ ...deps, dirtyFields: { credentials: { oauths: true } } });
  assert.equal(keepSavedClaudeOAuth, false);
  const next = { ...entry, name: 'Changed name', projectId: 'project-fixture' };
  const result = await makeSubmitHarness({ ...deps, keepSavedClaudeOAuth, derivedChannelType: 'claudecode', isClaudeCodeType: true }).run(baseValues({ type: 'claudecode', credentials: { oauths: [next] } }));
  assert.deepEqual(result.edit[0].input.credentials.oauths, [next]);
});

test('removing the last named entry sends an explicit empty list rather than silently retaining stored credentials', async () => {
  const result = await makeSubmitHarness({
    isEdit: true, currentRow: { id: 'channel-fixture', type: 'codex', settings: {} },
    form: { formState: { dirtyFields: { credentials: { oauths: true } } }, reset: () => {}, setError: () => {} },
  }).run(baseValues({ credentials: { oauths: [], apiKeys: [] } }));
  assert.deepEqual(result.edit[0].input.credentials.oauths, []);
});

test('invalid named OAuth draft stays open and reports a field error without invoking mutations', async () => {
  const result = await makeSubmitHarness().run(baseValues({ credentials: { oauths: [{ id: 'broken', credentials: {} }] } }));
  assert.equal(result.create.length, 0);
  assert.equal(result.closed, false);
  assert.equal(result.formErrors[0].field, 'credentials.oauths');
  assert.match(result.toastErrors[0], /credentialsInvalid/);
});

for (const type of ['codex', 'claudecode']) {
  test(`${type} third-party production submit drops inherited named OAuth and permits empty relay key`, async () => {
    const result = await makeSubmitHarness({ derivedChannelType: type, authMode: 'third-party' }).run(baseValues({ type, credentials: { apiKeys: [], isOAuth: true, oauths: [{ id: 'old', credentials: { accessToken: 'fixture' } }] } }));
    assert.equal(result.create.length, 1);
    assert.deepEqual(result.create[0].credentials, { apiKeys: [], vertexApiKeys: undefined, vertexServiceAccounts: undefined });
  });
}

test('onSubmit is wired to normalizeSubmitCredentials at the shared submit credentials seam', () => {
  const onSubmitNode = findOnSubmitInitializer();
  assert.ok(onSubmitNode, 'onSubmit handler must exist');
  const submitSource = onSubmitNode.getText(dialogAst);
  assert.match(
    submitSource,
    /const submittedCredentials = normalizeSubmitCredentials\(valuesForSubmit\.credentials,\s*valuesForSubmit\.type \?\? currentRow\?\.type\);/,
    'onSubmit must normalize submittedCredentials once before create/edit/duplicate branching'
  );
});
