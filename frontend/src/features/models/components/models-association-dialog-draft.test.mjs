// 职责: 直接执行模型关联生产转换接缝，验证条件关闭、保存回读及行隔离。
// 关联文件:
//   frontend/src/features/models/components/models-association-dialog.tsx
// 注意事项: 不挂载 DOM；沿用现有编辑器的一层分组规范化，不重写条件语义。
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import test from 'node:test';
import ts from 'typescript';

const source = readFileSync(new URL('./models-association-dialog.tsx', import.meta.url), 'utf8');
const ast = ts.createSourceFile('models-association-dialog.tsx', source, ts.ScriptTarget.Latest, true, ts.ScriptKind.TSX);
const functions = ['associationModelID', 'isCompleteAssociationFormRow', 'buildExcludeInput', 'formAssociationToInput', 'formAssociationToModelAssociation', 'modelAssociationToFormRow', 'readPromptTokensCondition', 'normalizeWhenCondition', 'sanitizeWhenCondition', 'buildAssociationWhen', 'isValidConditionOperator', 'resolveWhenFilterField'];
const constants = ['requestFormatConditionOptions', 'contentFeatureConditionFields', 'whenFilterFields', 'REQUEST_HEADER_FIELD_PREFIX', 'DEFAULT_WHEN_CONDITION', 'DEFAULT_WHEN_GROUP', 'MAX_WHEN_CONDITION_DEPTH'];
const statements = ast.statements.filter((node) => ts.isFunctionDeclaration(node) ? functions.includes(node.name?.text) : ts.isVariableStatement(node) && node.declarationList.declarations.some((decl) => constants.includes(decl.name.getText(ast))));
assert.equal(statements.length, functions.length + constants.length);
const output = ts.transpileModule(statements.map((node) => node.getText(ast)).join('\n'), { compilerOptions: { target: ts.ScriptTarget.ES2023, module: ts.ModuleKind.CommonJS } }).outputText;
const api = new Function(`${output}\nreturn { ${functions.join(',')} };`)();
const leaf = (value) => ({ type: 'condition', field: 'prompt_tokens', operator: 'gte', value });
const tree = { groups: [{ type: 'group', logic: 'and', conditions: [leaf(123), { type: 'condition', field: 'stream', operator: 'eq', value: true }] }] };
const base = { type: 'model', modelId: 'fixture-model', whenEnabled: true, whenCondition: tree };

for (const type of ['model', 'channel_model', 'regex', 'channel_regex', 'channel_tags_model', 'channel_tags_regex']) {
  test(`${type} condition off persists draft through production save/read/open conversions`, () => {
    const row = { ...base, type, channelId: 7, channelTags: ['fixture'], pattern: '^fixture', whenEnabled: false };
    const before = structuredClone(row);
    const input = api.formAssociationToInput(row);
    assert.equal(input.when.enabled, false);
    assert.deepEqual(input.when.condition.conditions, tree.groups);
    const persisted = JSON.parse(JSON.stringify(api.formAssociationToModelAssociation(row)));
    const reopened = api.modelAssociationToFormRow(persisted);
    assert.equal(reopened.whenEnabled, false);
    assert.deepEqual(reopened.whenCondition, tree);
    const enabled = api.formAssociationToInput({ ...reopened, whenEnabled: true });
    assert.equal(enabled.when.enabled, true);
    assert.deepEqual(enabled.when.condition, input.when.condition);
    assert.deepEqual(row, before);
  });
}

test('empty and legacy absent conditions stay empty; enabled empty data gets only an editable draft group', () => {
  assert.equal(api.formAssociationToInput({ ...base, whenCondition: { groups: [] } }).when, undefined);
  for (const when of [undefined, null, { enabled: false }, { enabled: false, condition: null }]) {
    const row = api.modelAssociationToFormRow({ type: 'model', modelId: { modelId: 'fixture' }, when });
    assert.equal(row.whenEnabled, false);
    assert.deepEqual(row.whenCondition, { groups: [] });
  }
  const row = api.modelAssociationToFormRow({ type: 'model', modelId: { modelId: 'fixture' }, when: { enabled: true } });
  assert.equal(row.whenEnabled, true);
  assert.deepEqual(row.whenCondition.groups, [{ type: 'group', logic: 'and', conditions: [] }]);
  assert.equal(api.formAssociationToInput(row).when, undefined);
});

test('deep legacy AND groups normalize to supported depth and retain every leaf through disabled save/read', () => {
  const nested = { type: 'group', logic: 'and', conditions: [leaf('10'), { type: 'group', logic: 'and', conditions: [leaf(20), { type: 'group', logic: 'and', conditions: [leaf(30)] }] }] };
  const row = api.modelAssociationToFormRow({ type: 'model', modelId: { modelId: 'fixture' }, when: { enabled: false, condition: { type: 'group', logic: 'and', conditions: [nested] } } });
  const saved = api.formAssociationToModelAssociation(row);
  assert.deepEqual(saved.when.condition.conditions[0].conditions.map((node) => node.value), [10, 20, 30]);
  assert.deepEqual(api.modelAssociationToFormRow(saved).whenCondition, row.whenCondition);
  assert.equal(saved.when.enabled, false);
});

test('switching association rows and toggling a reopened draft never modifies the other row or source snapshot', () => {
  const rowA = api.formAssociationToModelAssociation({ ...base, whenEnabled: false });
  const rowB = api.formAssociationToModelAssociation({ ...base, modelId: 'other-model', whenCondition: { groups: [{ type: 'group', logic: 'or', conditions: [leaf(999)] }] } });
  const before = structuredClone([rowA, rowB]);
  const a = api.modelAssociationToFormRow(rowA), b = api.modelAssociationToFormRow(rowB);
  a.whenEnabled = true;
  a.whenCondition.groups[0].conditions[0].value = 456;
  assert.equal(api.formAssociationToInput(a).when.enabled, true);
  assert.equal(api.formAssociationToInput(b).when.condition.conditions[0].conditions[0].value, 999);
  assert.deepEqual([rowA, rowB], before);
  assert.equal(api.formAssociationToInput({ type: 'model', modelId: '' }), undefined);
});
