// 职责: 执行清理表单生产组件的保存及开关 handler，验证零天回显、独立选项与 pending/error。
// 关联文件:
//   frontend/src/features/system/components/storage-policy-settings.tsx
// 注意事项: 调度和 mutation transport 隔离；禁止调用真实 preview/GC/数据库。
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { createRequire } from 'node:module';
import test from 'node:test';
import ts from 'typescript';

const require = createRequire(import.meta.url);
const source = readFileSync(new URL('./storage-policy-settings.tsx', import.meta.url), 'utf8');
const ast = ts.createSourceFile('storage-policy-settings.tsx', source, ts.ScriptTarget.Latest, true, ts.ScriptKind.TSX);
const sourceBody = ast.statements.filter((node) => !ts.isImportDeclaration(node)).map((node) => node.getText(ast)).join('\n');
const output = ts.transpileModule(sourceBody, { compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2023, jsx: ts.JsxEmit.ReactJSX } }).outputText;
const flatten = (node) => !node || typeof node !== 'object' ? [] : [node, ...[node.props?.children].flat(Infinity).flatMap(flatten)];
const types = ['requests', 'usage_logs', 'request_bodies', 'response_bodies', 'response_chunks'];
function fixture() {
  return { storeChunks: false, livePreview: false, storeRequestBody: true, discardBase64Media: false, requestBodyZstd: false, storeResponseBody: true, cleanupOptions: types.map((resourceType) => ({ resourceType, enabled: false, cleanupDays: 0 })) };
}
function harness(initial = fixture(), { canWrite = true } = {}) {
  let policy = initial, loading = false, cursor = 0, effectCursor = 0;
  let queryState = { isPending: false, isError: false, isFetching: false }, mutationError = false;
  let refetches = 0;
  const slots = [], effectDeps = [], effects = [], calls = [];
  let mutate = async (input) => { policy = structuredClone(input); };
  const deps = {
    React: { useCallback: (callback) => callback },
    useState: (initialState) => { const index = cursor++; if (!(index in slots)) slots[index] = typeof initialState === 'function' ? initialState() : initialState; return [slots[index], (next) => { slots[index] = typeof next === 'function' ? next(slots[index]) : next; }]; },
    useRef: (initialValue) => ({ current: initialValue }),
    useEffect: (callback, args) => { const index = effectCursor++; if (!effectDeps[index] || args.some((arg, i) => arg !== effectDeps[index][i])) { effectDeps[index] = args; effects.push(callback); } },
    useTranslation: () => ({ t: (key) => key, i18n: { language: 'en' } }),
    useSystemContext: () => ({ isLoading: loading, setIsLoading: (next) => { loading = next; } }),
    usePermissions: () => ({ hasSystemScope: (scope) => scope === 'write_settings' && canWrite }),
    useStoragePolicy: () => ({ data: policy, ...queryState, refetch: async () => { refetches++; } }),
    useUpdateStoragePolicy: () => ({ isPending: loading, isError: mutationError, mutateAsync: async (input) => { calls.push(structuredClone(input)); try { const result = await mutate(input); mutationError = false; return result; } catch (error) { mutationError = true; throw error; } } }),
    useTriggerGcCleanup: () => ({ isPending: false, mutate: () => assert.fail('GC must never run') }),
    previewGcCleanup: () => assert.fail('preview must never run'),
  };
  for (const name of ['AlertDialog', 'AlertDialogAction', 'AlertDialogCancel', 'AlertDialogContent', 'AlertDialogDescription', 'AlertDialogFooter', 'AlertDialogHeader', 'AlertDialogTitle', 'AlertDialogTrigger', 'Button', 'Card', 'CardContent', 'CardDescription', 'CardHeader', 'CardTitle', 'Input', 'Label', 'Switch', 'Loader2', 'Save', 'Play']) deps[name] = name;
  const exports = {};
  new Function(...Object.keys(deps), 'exports', 'require', output)(...Object.values(deps), exports, require);
  const render = () => { cursor = 0; effectCursor = 0; const tree = exports.StoragePolicySettings(); while (effects.length) effects.shift()(); return tree; };
  const row = (tree, type) => flatten(tree).find((node) => node.props?.id === `storage-cleanup-option-${type}`);
  const toggle = (tree, type, enabled) => flatten(row(tree, type)).find((node) => node.type === 'Switch').props.onCheckedChange(enabled);
  const save = (tree) => flatten(tree).find((node) => node.type === 'Button' && node.props.onClick?.name === 'handleSave');
  return { render, toggle, save, row, calls, getPolicy: () => structuredClone(policy), setPolicy: (next) => { policy = next; }, setMutation: (next) => { mutate = next; }, setQueryState: (next) => { queryState = { ...queryState, ...next }; }, refetches: () => refetches, isLoading: () => loading };
}

test('disabled zero-day options execute real save payload, re-read as zero, and retain unrelated flags', async () => {
  const h = harness();
  let tree = h.render();
  flatten(tree).find((node) => node.props?.id === 'storage-policy-live-preview').props.onCheckedChange(true);
  tree = h.render();
  assert.equal(h.save(tree).props.disabled, false);
  await h.save(tree).props.onClick();
  assert.equal(h.calls.length, 1);
  assert.ok(h.calls[0].cleanupOptions.every((option) => !option.enabled && option.cleanupDays === 0));
  assert.equal(h.calls[0].storeRequestBody, true);
  assert.equal(h.calls[0].livePreview, true);
  const reloaded = harness(h.calls[0]);
  let next = reloaded.render();
  assert.equal(reloaded.save(next).props.disabled, true);
  for (const type of types) assert.equal(flatten(reloaded.row(next, type)).find((node) => node.type === 'Switch').props.checked, false);
  // Re-enable each independently using actual row callback and save handler.
  for (const [type, days] of [['requests', 3], ['usage_logs', 30], ['request_bodies', 7], ['response_bodies', 7], ['response_chunks', 3]]) {
    const isolated = harness(h.calls[0]);
    const before = isolated.render();
    isolated.toggle(before, type, true);
    const after = isolated.render();
    const input = flatten(isolated.row(after, type)).find((node) => node.type === 'Input');
    assert.equal(input.props.value, days);
    await isolated.save(after).props.onClick();
    const payload = isolated.calls[0];
    assert.deepEqual(payload.cleanupOptions.find((option) => option.resourceType === type), { resourceType: type, enabled: true, cleanupDays: days });
    assert.ok(payload.cleanupOptions.filter((option) => option.resourceType !== type).every((option) => !option.enabled && option.cleanupDays === 0));
  }
});

test('positive custom days survive disable/save/reload/re-enable through actual callbacks', async () => {
  const policy = fixture();
  policy.cleanupOptions[0] = { resourceType: 'requests', enabled: true, cleanupDays: 17 };
  const h = harness(policy);
  h.toggle(h.render(), 'requests', false);
  await h.save(h.render()).props.onClick();
  assert.equal(h.calls[0].cleanupOptions[0].cleanupDays, 17);
  const reloaded = harness(h.calls[0]);
  reloaded.toggle(reloaded.render(), 'requests', true);
  await reloaded.save(reloaded.render()).props.onClick();
  assert.equal(reloaded.calls[0].cleanupOptions[0].cleanupDays, 17);
});

test('real save handler consumes failure, releases loading, retains draft and successfully retries', async () => {
  const h = harness();
  h.toggle(h.render(), 'usage_logs', true);
  const savedBeforeFailure = h.getPolicy();
  let reject;
  h.setMutation(() => new Promise((_resolve, fail) => { reject = fail; }));
  const pending = h.save(h.render()).props.onClick();
  assert.equal(h.isLoading(), true);
  const busy = h.render();
  assert.equal(h.save(busy).props.disabled, true);
  assert.ok(flatten(busy).filter((node) => node.type === 'Switch').every((node) => node.props.disabled));
  reject(new Error('synthetic save failure'));
  await assert.doesNotReject(pending);
  assert.equal(h.isLoading(), false);
  const failed = h.render();
  assert.equal(h.save(failed).props.disabled, false);
  assert.equal(flatten(h.row(failed, 'usage_logs')).find((node) => node.type === 'Input').props.value, 30);
  assert.deepEqual(h.getPolicy(), savedBeforeFailure);
  assert.ok(h.calls[0].cleanupOptions.filter((option) => option.resourceType !== 'usage_logs').every((option) => !option.enabled && option.cleanupDays === 0));
  h.setMutation(async (input) => { h.setPolicy(structuredClone(input)); });
  await assert.doesNotReject(h.save(h.render()).props.onClick());
  assert.equal(h.isLoading(), false);
  assert.equal(h.calls.length, 2);
  assert.deepEqual(h.calls[1], h.calls[0]);
  assert.deepEqual(h.getPolicy(), h.calls[1]);
  assert.equal(h.save(h.render()).props.disabled, true);
});

test('query failure cannot save defaults and retry recovers the saved policy', async () => {
  const h = harness();
  h.setQueryState({ isError: true });
  const failed = h.render();
  assert.equal(h.save(failed), undefined);
  assert.ok(flatten(failed).some((node) => node.props?.role === 'alert'));
  await flatten(failed).find((node) => node.type === 'Button').props.onClick();
  assert.equal(h.refetches(), 1);
  h.setQueryState({ isFetching: true });
  assert.equal(h.save(h.render()), undefined);
  h.setQueryState({ isError: false, isFetching: false });
  assert.equal(h.save(h.render()).props.disabled, true);
  assert.equal(h.calls.length, 0);
});

test('read-only policy disables mutation controls and successful save clears only the pending draft', async () => {
  const readonly = harness(fixture(), { canWrite: false });
  const tree = readonly.render();
  assert.equal(readonly.save(tree).props.disabled, true);
  assert.ok(flatten(tree).filter((node) => node.type === 'Switch').every((node) => node.props.disabled));
  const h = harness();
  const toggle = (id, value) => flatten(h.render()).find((node) => node.props?.id === id).props.onCheckedChange(value);
  toggle('storage-policy-request-body-zstd', true);
  toggle('storage-policy-discard-base64-media', true);
  await h.save(h.render()).props.onClick();
  assert.equal(h.calls[0].requestBodyZstd, true);
  assert.equal(h.calls[0].discardBase64Media, true);
  assert.equal(h.save(h.render()).props.disabled, true);
  toggle('storage-policy-live-preview', true);
  await h.save(h.render()).props.onClick();
  assert.equal(Object.hasOwn(h.calls[1], 'requestBodyZstd'), false);
  assert.equal(h.calls[1].discardBase64Media, true);
});
