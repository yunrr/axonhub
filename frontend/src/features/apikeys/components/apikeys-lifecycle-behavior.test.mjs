// 职责: 执行 API Key 生产 hook、表单及菜单入口，覆盖自定义创建/旋转、归档删除与失败保留。
// 关联文件:
//   frontend/src/features/apikeys/data/apikeys.ts
//   frontend/src/features/apikeys/data/schema.ts
//   frontend/src/features/apikeys/components/apikeys-create-dialog.tsx
//   frontend/src/features/apikeys/components/apikeys-rotate-dialog.tsx
//   frontend/src/features/apikeys/components/data-table-row-actions.tsx
// 注意事项: transport、React 调度和表单容器隔离；不证明后端授权、noauth 拒绝或数据库事务。
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { createRequire } from 'node:module';
import test from 'node:test';
import ts from 'typescript';
import { z } from 'zod';

const require = createRequire(import.meta.url);
const root = new URL('../../../', import.meta.url);
const placeholderKey = 'sk-PLACEHOLDER-CUSTOM-KEY-ONLY';
const returnedKey = 'sk-PLACEHOLDER-SERVER-RESULT-ONLY';
const projectId = 'project-placeholder';
const fixtureKey = (overrides = {}) => ({
  id: 'key-placeholder', name: 'Synthetic lifecycle key', type: 'personal', status: 'enabled',
  key: returnedKey, createdAt: '2026-01-01T00:00:00Z', updatedAt: '2026-01-01T00:00:00Z',
  user: { id: 'user-placeholder' }, scopes: [], allowedIps: [], ...overrides,
});

// Keep complete production function bodies and JSX. Only imports are rebound;
// a new/unhandled dependency fails on execution rather than reaching real I/O.
function compile(relative, dependencies = {}) {
  const source = readFileSync(new URL(relative, root), 'utf8');
  const ast = ts.createSourceFile(relative, source, ts.ScriptTarget.Latest, true,
    relative.endsWith('.tsx') ? ts.ScriptKind.TSX : ts.ScriptKind.TS);
  const names = new Set();
  for (const statement of ast.statements) {
    if (!ts.isImportDeclaration(statement) || statement.importClause?.isTypeOnly) continue;
    const clause = statement.importClause;
    if (clause?.name) names.add(clause.name.text);
    if (clause?.namedBindings && ts.isNamedImports(clause.namedBindings)) {
      for (const element of clause.namedBindings.elements) if (!element.isTypeOnly) names.add(element.name.text);
    }
  }
  if (Object.hasOwn(dependencies, 'setTimeout')) names.add('setTimeout');
  const body = ast.statements.filter((statement) => !ts.isImportDeclaration(statement))
    .map((statement) => statement.getText(ast)).join('\n');
  const output = ts.transpileModule(body, {
    compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2023, jsx: ts.JsxEmit.ReactJSX },
    fileName: relative,
  }).outputText;
  const exports = {};
  const jsxRequire = (name) => {
    assert.equal(name, 'react/jsx-runtime', `unexpected runtime import in ${relative}`);
    return require(name);
  };
  new Function(...names, 'exports', 'require', output)(
    ...[...names].map((name) => Object.hasOwn(dependencies, name) ? dependencies[name] : name), exports, jsxRequire);
  return exports;
}

// Execute the actual schema declarations with zod; no replacement validator or
// copied schema. The selected user declaration itself has no imported helpers.
function declarations(relative, selected, dependencies) {
  const source = readFileSync(new URL(relative, root), 'utf8');
  const ast = ts.createSourceFile(relative, source, ts.ScriptTarget.Latest, true);
  const statements = ast.statements.filter((statement) =>
    ts.isVariableStatement(statement) && statement.declarationList.declarations.some((declaration) =>
      ts.isIdentifier(declaration.name) && selected.includes(declaration.name.text)));
  assert.equal(statements.length, selected.length, `missing production schema in ${relative}`);
  const output = ts.transpileModule(statements.map((statement) => statement.getText(ast)).join('\n'), {
    compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2023 },
  }).outputText;
  const exports = {};
  new Function(...Object.keys(dependencies), 'exports', output)(...Object.values(dependencies), exports);
  return exports;
}
const { userSchema } = declarations('features/users/data/schema.ts', ['userStatusSchema', 'userSchema'], { z });
const schemas = declarations('features/apikeys/data/schema.ts', [
  'apiKeyTypeSchema', 'apiKeyStatusSchema', 'channelTagsMatchModeSchema', 'channelTagsMatchModeFieldSchema',
  'apiKeySchema', 'createApiKeyInputSchema', 'updateApiKeyInputSchemaFactory',
], { z, userSchema });
const ipPayload = compile('features/apikeys/data/allowed-ips-payload.ts');

const nodes = (tree) => !tree || typeof tree !== 'object' ? []
  : [tree, ...[tree.props?.children].flat(Infinity).flatMap(nodes)];
const text = (tree) => tree == null || typeof tree === 'boolean' ? ''
  : Array.isArray(tree) ? tree.map(text).join('')
    : typeof tree === 'object' ? text(tree.props?.children) : String(tree);
const find = (tree, predicate) => {
  const result = nodes(tree).find(predicate);
  assert.ok(result, 'expected rendered production element');
  return result;
};
const byText = (tree, type, label) => nodes(tree).find((node) => node.type === type && text(node).includes(label));
const deferred = () => {
  let resolve, reject;
  const promise = new Promise((ok, fail) => { resolve = ok; reject = fail; });
  return { promise, resolve, reject };
};

function harness({ selected = fixtureKey(), scopes = ['read_api_keys', 'write_api_keys', 'write_users', 'write_roles'],
  owner = false, userId = 'user-placeholder', selectedKeys = [], initialForm = {} } = {}) {
  let cursor = 0, effectCursor = 0, pending = 0, activeForm;
  let response = { createAPIKey: fixtureKey() }, failure;
  let selectedRows = selectedKeys.map((original) => ({ original }));
  const slots = [], effectDeps = [], queuedEffects = [], requests = [], successes = [], errors = [], invalidations = [];
  const opened = [], closed = [], copied = [], selectedUpdates = [], resets = [];
  const authUser = { id: userId, isOwner: owner, scopes: [], projects: [{ projectID: projectId, effectiveScopes: scopes }] };
  const context = {
    isDialogOpen: { create: true, rotate: true, edit: true, delete: true, bulkDelete: true, archive: true, status: true },
    selectedApiKey: selected, selectedApiKeys: selectedKeys,
    openDialog: (...args) => opened.push(args), closeDialog: (...args) => closed.push(args),
    setSelectedApiKey: (value) => { context.selectedApiKey = value; selectedUpdates.push(value); },
    setSelectedApiKeys: (value) => { context.selectedApiKeys = value; },
    resetRowSelection: () => resets.push('selection'), setResetRowSelection: () => {},
  };
  const react = {
    useState: (initial) => {
      const index = cursor++;
      if (!(index in slots)) slots[index] = typeof initial === 'function' ? initial() : initial;
      return [slots[index], (next) => { slots[index] = typeof next === 'function' ? next(slots[index]) : next; }];
    },
    useMemo: (callback) => callback(), useCallback: (callback) => callback,
    useEffect: (callback, args) => {
      const index = effectCursor++;
      if (!effectDeps[index] || args.some((arg, i) => arg !== effectDeps[index][i])) {
        effectDeps[index] = args;
        queuedEffects.push(callback);
      }
    },
  };
  const common = {
    ...react, React: react, z, ...schemas, ...ipPayload,
    useTranslation: () => ({ t: (key) => key }),
    useSelectedProjectId: () => projectId,
    useAuthStore: (selector) => selector({ auth: { user: authUser } }),
    useMe: () => ({ data: undefined }),
    useApiKeysContext: () => context,
    useCopyToClipboard: ({ text: value }) => ({ isCopied: false, handleCopy: () => copied.push(value) }),
  };
  // Real permission computation and guard, not a duplicated allow/deny predicate.
  const permissions = compile('hooks/usePermissions.ts', common);
  common.usePermissions = permissions.usePermissions;
  Object.assign(common, compile('components/permission-guard.tsx', common));
  const hookDependencies = {
    ...common,
    useRequestPermissions: () => ({ canViewUsers: scopes.includes('read_users') }),
    useErrorHandler: () => ({ handleError: (...args) => errors.push(args) }),
    useQueryClient: () => ({ invalidateQueries: (options) => invalidations.push(options) }),
    toast: { success: (...args) => successes.push(args) },
    graphqlRequest: async (...args) => {
      requests.push(structuredClone(args));
      if (failure) throw failure;
      return typeof response === 'function' ? response(...args) : response;
    },
    // Mimic only TanStack's callback scheduling. mutationFn/onSuccess/onError
    // below are the real production closures, including all variables/toasts.
    useMutation: (options) => ({
      get isPending() { return pending > 0; },
      mutateAsync: async (variables) => {
        pending++;
        try {
          const result = await options.mutationFn(variables);
          await options.onSuccess?.(result, variables);
          return result;
        } catch (error) {
          await options.onError?.(error, variables);
          throw error;
        } finally { pending--; }
      },
    }),
  };
  const hooks = compile('features/apikeys/data/apikeys.ts', hookDependencies);
  Object.assign(common, hooks);
  common.zodResolver = (schema) => schema;
  common.useForm = ({ defaultValues, resolver }) => {
    if (!activeForm) {
      let values = structuredClone({ ...defaultValues, ...initialForm });
      activeForm = {
        control: {}, watch: (name) => values[name], getValues: (name) => name ? values[name] : values,
        setValue: (name, value) => { values[name] = value; },
        reset: (next = defaultValues) => { resets.push('form'); values = structuredClone(next); },
        handleSubmit: (handler) => async () => handler(resolver.parse(values)),
      };
    }
    return activeForm;
  };
  common.setTimeout = (callback) => callback();
  common.getCoreRowModel = common.getFacetedRowModel = common.getFacetedUniqueValues = () => () => {};
  common.useReactTable = () => ({
    getFilteredSelectedRowModel: () => ({ rows: selectedRows }),
    getHeaderGroups: () => [], getRowModel: () => ({ rows: [] }),
  });
  const materialize = (tree) => {
    if (Array.isArray(tree)) return tree.map(materialize);
    if (!tree || typeof tree !== 'object') return tree;
    if (typeof tree.type === 'function') return materialize(tree.type(tree.props));
    if (tree.type === 'FormField') {
      const name = tree.props.name;
      return materialize(tree.props.render({ field: {
        name, value: activeForm.getValues(name), onChange: (value) => activeForm.setValue(name, value?.target ? value.target.value : value),
      } }));
    }
    return { type: tree.type, props: { ...tree.props, children: materialize(tree.props.children) } };
  };
  const mount = (file, exportedName, props = {}) => {
    const component = compile(`features/apikeys/components/${file}.tsx`, common)[exportedName];
    return () => {
      cursor = 0; effectCursor = 0;
      const tree = materialize(component(props));
      while (queuedEffects.length) queuedEffects.shift()();
      return tree;
    };
  };
  return {
    hooks, context, requests, successes, errors, invalidations, opened, closed, copied, selectedUpdates, resets,
    mount, form: () => activeForm,
    respond: (value) => { response = value; failure = undefined; }, fail: (value) => { failure = value; },
    selectRows: (values) => { selectedRows = values.map((original) => ({ original })); },
  };
}

function createHarness(options = {}) {
  const h = harness(options);
  h.render = h.mount('apikeys-create-dialog', 'ApiKeysCreateDialog');
  h.render();
  return h;
}
const submit = (h) => find(h.render(), (node) => node.type === 'form').props.onSubmit();
const rotate = (h) => find(h.render(), (node) => node.type === 'Button' && node.props.onClick?.name === 'handleRotate').props.onClick();
const input = (tree, name) => find(tree, (node) => node.type === 'Input' && (node.props.name === name || node.props.id === name));
const confirm = (h) => find(h.render(), (node) => node.type === 'ConfirmDialog').props.handleConfirm();

for (const type of ['user', 'personal']) {
  for (const [label, custom, expected] of [['custom', `  ${placeholderKey}  `, placeholderKey], ['blank', ' \t ', undefined], ['empty', '', undefined]]) {
    test(`F05 create ${type} ${label}: real form -> mutation variables -> server result`, async () => {
      const h = createHarness();
      h.form().setValue('type', type);
      h.form().setValue('name', 'Synthetic lifecycle key');
      input(h.render(), 'key').props.onChange({ target: { value: custom } });
      find(h.render(), (node) => node.type === 'Switch').props.onCheckedChange(true);
      const ipInput = find(h.render(), (node) => node.type === 'Input' && !node.props.name);
      ipInput.props.onChange({ target: { value: ' 192.0.2.0/24, , 198.51.100.1 ' } });
      const returned = fixtureKey({ type });
      h.respond({ createAPIKey: returned });
      await submit(h);
      assert.equal(h.requests.length, 1);
      assert.deepEqual(h.requests[0][1], {
        input: { name: 'Synthetic lifecycle key', type, scopes: undefined, allowedIps: ['192.0.2.0/24', '198.51.100.1'], projectID: projectId }, key: expected,
      });
      assert.deepEqual(h.requests[0][2], { 'X-Project-ID': projectId });
      assert.match(h.requests[0][0], /\$key: String/);
      assert.equal(Object.hasOwn(h.requests[0][1].input, 'key'), false);
      assert.deepEqual(h.selectedUpdates, [returned]);
      assert.deepEqual(h.opened, [['view', returned]]);
      assert.deepEqual(h.closed, [['create']]);
      assert.equal(h.form().getValues('key'), '');
      assert.equal(find(h.render(), (node) => node.type === 'Switch').props.checked, false);
      assert.deepEqual(h.invalidations, [{ queryKey: ['apiKeys'] }]);
      assert.deepEqual(h.successes, [['apikeys.messages.createSuccess']]);
      assert.equal(h.errors.length, 0);
    });
  }

  test(`F05 create ${type} failure keeps custom key/IP draft and retries once`, async () => {
    const h = createHarness();
    h.form().setValue('type', type); h.form().setValue('name', 'Synthetic draft');
    input(h.render(), 'key').props.onChange({ target: { value: ` ${placeholderKey} ` } });
    find(h.render(), (node) => node.type === 'Switch').props.onCheckedChange(true);
    find(h.render(), (node) => node.type === 'Input' && !node.props.name).props.onChange({ target: { value: '192.0.2.0/24' } });
    const wait = deferred(); h.respond(() => wait.promise);
    const saving = submit(h);
    assert.ok(nodes(h.render()).filter((node) => node.type === 'Button').every((node) => node.props.disabled));
    wait.reject(new Error('synthetic create denial'));
    await assert.doesNotReject(saving);
    assert.equal(input(h.render(), 'key').props.value, ` ${placeholderKey} `);
    assert.equal(find(h.render(), (node) => node.type === 'Input' && !node.props.name).props.value, '192.0.2.0/24');
    assert.equal(h.form().getValues('name'), 'Synthetic draft');
    assert.equal(h.closed.length + h.opened.length + h.resets.length + h.invalidations.length + h.successes.length, 0);
    assert.equal(h.errors.length, 1);
    assert.deepEqual(h.errors[0][1], { context: 'apikeys.dialogs.create.title' });
    assert.equal(find(h.render(), (node) => node.type === 'Button' && node.props.type === 'submit').props.disabled, false);
    h.respond({ createAPIKey: fixtureKey({ type }) });
    await submit(h);
    assert.deepEqual(h.requests[1], h.requests[0]);
    assert.equal(h.errors.length, 1); assert.equal(h.successes.length, 1);
  });

  for (const [label, custom, expected] of [['custom', `  ${placeholderKey}  `, placeholderKey], ['blank', ' \t ', undefined], ['empty', '', undefined]]) {
    test(`F05 rotate ${type} ${label}: variables, parsed echo, masked display and full explicit copy`, async () => {
      const h = harness({ selected: fixtureKey({ type, key: 'sk-PLACEHOLDER-OLD-ONLY' }) });
      h.render = h.mount('apikeys-rotate-dialog', 'ApiKeysRotateDialog');
      input(h.render(), 'rotate-custom-key').props.onChange({ target: { value: custom } });
      h.respond({ rotateAPIKey: fixtureKey({ type }) });
      await rotate(h);
      assert.deepEqual(h.requests[0][1], { id: 'key-placeholder', key: expected });
      assert.deepEqual(h.requests[0][2], { 'X-Project-ID': projectId });
      assert.equal(h.context.selectedApiKey.key, returnedKey);
      const shown = h.render();
      assert.equal(text(find(shown, (node) => node.type === 'code')), 'sk-...ONLY');
      assert.equal(text(shown).includes(returnedKey), false);
      assert.equal(nodes(shown).some((node) => node.props?.id === 'rotate-custom-key'), false);
      assert.equal(nodes(shown).some((node) => node.props?.onClick?.name === 'handleRotate'), false);
      find(shown, (node) => node.type === 'Button' && node.props.onClick?.name === 'handleCopy').props.onClick();
      assert.deepEqual(h.copied, [returnedKey]);
      assert.deepEqual(h.invalidations, [{ queryKey: ['apiKeys'] }, { queryKey: ['apiKey', 'key-placeholder'] }]);
      assert.deepEqual(h.successes, [['apikeys.messages.rotateSuccess']]);
      find(shown, (node) => node.type === 'Button' && node.props.onClick?.name === 'handleClose').props.onClick();
      assert.equal(input(h.render(), 'rotate-custom-key').props.value, '');
      assert.equal(nodes(h.render()).some((node) => node.type === 'code'), false);
    });
  }

  test(`F05 rotate ${type} rejection retains input/old key and consumes one error`, async () => {
    const h = harness({ selected: fixtureKey({ type, key: 'sk-PLACEHOLDER-OLD-ONLY' }) });
    h.render = h.mount('apikeys-rotate-dialog', 'ApiKeysRotateDialog');
    input(h.render(), 'rotate-custom-key').props.onChange({ target: { value: ` ${placeholderKey} ` } });
    const wait = deferred(); h.respond(() => wait.promise);
    const saving = rotate(h);
    assert.equal(find(h.render(), (node) => node.props.onClick?.name === 'handleRotate').props.disabled, true);
    wait.reject(new Error('synthetic rotate denial'));
    await assert.doesNotReject(saving);
    assert.equal(input(h.render(), 'rotate-custom-key').props.value, ` ${placeholderKey} `);
    assert.equal(h.context.selectedApiKey.key, 'sk-PLACEHOLDER-OLD-ONLY');
    assert.equal(h.selectedUpdates.length + h.invalidations.length + h.successes.length, 0);
    assert.equal(h.errors.length, 1);
    assert.deepEqual(h.errors[0][1], { context: 'apikeys.dialogs.rotate.title' });
    assert.equal(find(h.render(), (node) => node.props.onClick?.name === 'handleRotate').props.disabled, false);
    h.respond({ rotateAPIKey: fixtureKey({ type }) });
    await rotate(h);
    assert.deepEqual(h.requests[1], h.requests[0]);
    assert.equal(h.errors.length, 1); assert.equal(h.successes.length, 1);
  });
}

test('F05 create schema rejects empty name without dispatch; explicit project remains separate from custom key', async () => {
  const h = createHarness();
  await assert.rejects(submit(h));
  assert.equal(h.requests.length, 0);
  const result = await h.hooks.useCreateApiKey().mutateAsync({ input: { name: 'Explicit project', type: 'personal', projectID: 73 }, key: placeholderKey });
  assert.equal(h.requests[0][1].input.projectID, 73);
  assert.equal(h.requests[0][1].key, placeholderKey);
  assert.equal(result.createAPIKey.key, returnedKey);
});

test('F05 create permission effect removes user option without write_users AND write_roles; no noauth option', () => {
  for (const scopes of [['write_api_keys', 'write_users'], ['write_api_keys', 'write_roles']]) {
    const h = createHarness({ scopes, initialForm: { type: 'user' } });
    const tree = h.render();
    assert.equal(h.form().getValues('type'), 'personal');
    assert.deepEqual(nodes(tree).filter((node) => node.type === 'RadioGroupItem').map((node) => node.props.value), ['personal', 'service_account']);
    assert.equal(h.requests.length, 0);
  }
});

test('F05 service-account creation ignores custom key and retains scopes', async () => {
  const h = createHarness();
  h.form().setValue('name', 'Synthetic service account'); h.form().setValue('type', 'service_account');
  h.form().setValue('key', placeholderKey); h.form().setValue('scopes', ['read_channels']);
  assert.equal(nodes(h.render()).some((node) => node.type === 'Input' && node.props.name === 'key'), false);
  await submit(h);
  assert.equal(h.requests[0][1].key, undefined);
  assert.deepEqual(h.requests[0][1].input.scopes, ['read_channels']);
});

test('F05 rotation without selection does not dispatch; service account uses generated key', async () => {
  const absent = harness({ selected: null });
  absent.render = absent.mount('apikeys-rotate-dialog', 'ApiKeysRotateDialog');
  await rotate(absent);
  assert.equal(absent.requests.length, 0);
  const service = harness({ selected: fixtureKey({ type: 'service_account' }) });
  service.render = service.mount('apikeys-rotate-dialog', 'ApiKeysRotateDialog');
  service.respond({ rotateAPIKey: fixtureKey({ type: 'service_account' }) });
  assert.equal(nodes(service.render()).some((node) => node.props?.id === 'rotate-custom-key'), false);
  await rotate(service);
  assert.deepEqual(service.requests[0][1], { id: 'key-placeholder', key: undefined });
});

test('F05 rotate rejects malformed server result before success echo or invalidation', async () => {
  const h = harness(); h.render = h.mount('apikeys-rotate-dialog', 'ApiKeysRotateDialog');
  h.respond({ rotateAPIKey: { id: 'key-placeholder', key: returnedKey } });
  await rotate(h);
  assert.equal(h.errors.length, 1);
  assert.equal(h.selectedUpdates.length + h.successes.length + h.invalidations.length, 0);
});

test('F05 edit echo masks stored secret until explicit reveal and never includes it in update variables', async () => {
  const h = harness(); h.render = h.mount('apikeys-edit-dialog', 'ApiKeysEditDialog');
  h.render();
  assert.equal(input(h.render(), 'name').props.value, 'Synthetic lifecycle key');
  assert.equal(text(h.render()).includes(returnedKey), false);
  byText(h.render(), 'Button', 'apikeys.actions.show').props.onClick();
  assert.equal(text(h.render()).includes(returnedKey), true);
  byText(h.render(), 'Button', 'apikeys.actions.hide').props.onClick();
  assert.equal(text(h.render()).includes(returnedKey), false);
  h.respond({ updateAPIKey: fixtureKey() });
  await submit(h);
  assert.deepEqual(h.requests[0][1], { id: 'key-placeholder', input: { name: 'Synthetic lifecycle key', clearAllowedIps: true } });
});

for (const [status, target] of [['enabled', 'archived'], ['disabled', 'archived'], ['archived', 'enabled']]) {
  test(`F05 archive dialog ${status} -> ${target} sends real status variables`, async () => {
    const h = harness({ selected: fixtureKey({ status }) });
    h.render = h.mount('apikeys-archive-dialog', 'ApiKeysArchiveDialog');
    h.respond({ updateAPIKeyStatus: fixtureKey({ status: target }) });
    await confirm(h);
    assert.deepEqual(h.requests[0][1], { id: 'key-placeholder', status: target });
    assert.deepEqual(h.requests[0][2], { 'X-Project-ID': projectId });
    assert.deepEqual(h.invalidations, [{ queryKey: ['apiKeys'] }, { queryKey: ['apiKey', 'key-placeholder'] }]);
    assert.deepEqual(h.closed, [['archive']]); assert.deepEqual(h.resets, ['selection']);
    assert.equal(h.successes.length, 1); assert.equal(h.errors.length, 0);
  });
}

for (const [file, name, responseField, variables, closing] of [
  ['apikeys-delete-dialog', 'ApiKeysDeleteDialog', 'deleteAPIKey', 'key-placeholder', ['delete']],
  ['apikeys-bulk-delete-dialog', 'ApiKeysBulkDeleteDialog', 'bulkDeleteAPIKeys', ['key-placeholder', 'key-placeholder-2'], []],
]) {
  test(`F05 ${file} sends exact IDs, preserves failure selection and only clears after success`, async () => {
    const selectedKeys = [fixtureKey({ status: 'archived' }), fixtureKey({ id: 'key-placeholder-2', status: 'archived' })];
    const h = harness({ selected: selectedKeys[0], selectedKeys });
    h.render = h.mount(file, name);
    const wait = deferred(); h.respond(() => wait.promise);
    const deleting = confirm(h);
    assert.equal(find(h.render(), (node) => node.type === 'ConfirmDialog').props.disabled, true);
    wait.reject(new Error('synthetic delete denial'));
    await assert.doesNotReject(deleting);
    assert.deepEqual(h.requests[0][1], Array.isArray(variables) ? { ids: variables } : { id: variables });
    assert.equal(h.errors.length, 1);
    assert.equal(h.closed.length + h.resets.length + h.invalidations.length + h.successes.length, 0);
    assert.deepEqual(h.context.selectedApiKeys, selectedKeys);
    assert.equal(h.context.selectedApiKey.id, 'key-placeholder');
    assert.equal(find(h.render(), (node) => node.type === 'ConfirmDialog').props.disabled, false);
    h.respond({ [responseField]: true });
    await confirm(h);
    assert.deepEqual(h.requests[1], h.requests[0]);
    assert.deepEqual(h.closed, [closing]); assert.deepEqual(h.resets, ['selection']);
    if (Array.isArray(variables)) assert.deepEqual(h.context.selectedApiKeys, []);
    assert.deepEqual(h.invalidations, [{ queryKey: ['apiKeys'] }]);
    assert.equal(h.successes.length, 1); assert.equal(h.errors.length, 1);
  });
}

for (const [file, name] of [['apikeys-archive-dialog', 'ApiKeysArchiveDialog'], ['apikeys-status-dialog', 'ApiKeysStatusDialog']]) {
  test(`F05 ${file} rejection keeps selection and releases confirmation without duplicate error`, async () => {
    const h = harness(); h.render = h.mount(file, name);
    h.fail(new Error('synthetic status denial'));
    await assert.doesNotReject(confirm(h));
    assert.deepEqual(h.requests[0][1], { id: 'key-placeholder', status: file === 'apikeys-status-dialog' ? 'disabled' : 'archived' });
    assert.equal(h.errors.length, 1);
    assert.equal(h.closed.length + h.resets.length + h.invalidations.length + h.successes.length, 0);
    assert.equal(find(h.render(), (node) => node.type === 'ConfirmDialog').props.disabled, false);
  });
}

test('F05 delete dialogs expose no confirm for absent single/empty bulk selection', () => {
  const h = harness({ selected: null, selectedKeys: [] });
  assert.equal(h.mount('apikeys-delete-dialog', 'ApiKeysDeleteDialog')(), null);
  assert.equal(h.mount('apikeys-bulk-delete-dialog', 'ApiKeysBulkDeleteDialog')(), null);
  assert.equal(h.requests.length, 0);
});

for (const status of ['enabled', 'disabled', 'archived']) {
  test(`F05 row menu ${status}: delete requires archived, rotation opens exact selected key`, () => {
    const key = fixtureKey({ status }); const h = harness({ selected: key });
    const tree = h.mount('data-table-row-actions', 'DataTableRowActions', { row: { original: key } })();
    const deleting = byText(tree, 'DropdownMenuItem', 'common.buttons.delete');
    assert.equal(!!deleting, status === 'archived');
    if (deleting) { deleting.props.onClick(); assert.deepEqual(h.opened.pop(), ['delete', key]); }
    byText(tree, 'DropdownMenuItem', 'apikeys.dialogs.rotate.title').props.onClick();
    assert.deepEqual(h.opened.pop(), ['rotate', key]);
    assert.equal(!!byText(tree, 'DropdownMenuItem', 'common.buttons.disable'), status === 'enabled');
    assert.equal(!!byText(tree, 'DropdownMenuItem', 'common.buttons.enable'), status === 'disabled');
    assert.equal(h.requests.length, 0);
  });
}

for (const [label, scopes, user, owner, allowed] of [
  ['read only', ['read_api_keys'], 'user-placeholder', false, false],
  ['no scopes', [], 'user-placeholder', false, false],
  ['another personal owner', ['read_api_keys', 'write_api_keys'], 'other-placeholder', false, false],
  ['system owner', [], 'other-placeholder', true, true],
]) {
  test(`F05 row permission ${label}: denied mutation actions cannot dispatch`, () => {
    const key = fixtureKey({ status: 'archived' });
    const h = harness({ scopes, userId: user, owner });
    const tree = h.mount('data-table-row-actions', 'DataTableRowActions', { row: { original: key } })();
    const action = byText(tree, 'DropdownMenuItem', 'common.buttons.delete');
    assert.equal(!!action, allowed);
    if (action) action.props.onClick();
    else for (const label of ['common.actions.edit', 'common.buttons.restore', 'apikeys.dialogs.rotate.title']) {
      assert.equal(byText(tree, 'DropdownMenuItem', label), undefined);
    }
    assert.equal(h.opened.length, allowed ? 1 : 0); assert.equal(h.requests.length, 0);
  });
}

test('F05 noauth row has no rotate action, even with synthetic nonempty key (UI gate only)', () => {
  const key = fixtureKey({ type: 'noauth' }); const h = harness();
  const tree = h.mount('data-table-row-actions', 'DataTableRowActions', { row: { original: key } })();
  assert.equal(byText(tree, 'DropdownMenuItem', 'apikeys.dialogs.rotate.title'), undefined);
  assert.equal(h.opened.length + h.requests.length, 0);
});

for (const allowed of [false, true]) {
  test(`F05 primary create permission ${allowed}: real PermissionGuard controls dialog dispatch`, () => {
    const h = harness({ scopes: allowed ? ['write_api_keys'] : ['read_api_keys'] });
    const tree = h.mount('apikeys-primary-buttons', 'ApiKeysPrimaryButtons')();
    const button = byText(tree, 'Button', 'apikeys.createApiKey');
    assert.equal(!!button, allowed);
    if (button) button.props.onClick();
    assert.deepEqual(h.opened, allowed ? [['create']] : []);
    assert.equal(h.requests.length, 0);
  });
}

for (const [label, statuses, canWrite, allowed] of [
  ['empty', [], true, false], ['mixed', ['archived', 'enabled'], true, false],
  ['all archived', ['archived', 'archived'], true, true], ['read only', ['archived'], false, false],
]) {
  test(`F05 bulk delete gate ${label}: real table requires nonempty archived selection and write permission`, () => {
    const selectedKeys = statuses.map((status, i) => fixtureKey({ id: `key-placeholder-${i}`, status }));
    const h = harness({ selectedKeys });
    const tree = h.mount('apikeys-table', 'ApiKeysTable', {
      columns: [], data: selectedKeys, loading: false, pageSize: 10, searchFilter: '', statusFilter: [], userFilter: [], sorting: [], canWrite,
    })();
    const button = nodes(tree).find((node) => node.type === 'Button' && node.props.title === 'common.buttons.delete');
    assert.equal(!!button, allowed);
    if (button) button.props.onClick();
    assert.deepEqual(h.opened, allowed ? [['bulkDelete']] : []);
    assert.deepEqual(h.context.selectedApiKeys, selectedKeys);
    assert.equal(h.requests.length, 0);
  });
}
