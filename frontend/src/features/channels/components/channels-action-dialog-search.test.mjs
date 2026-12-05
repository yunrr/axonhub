// 职责: 执行两种现有选择控件的生产渲染与 handler，证明默认模型搜索不能等价替换。
// 关联文件:
//   frontend/src/components/select-dropdown.tsx
//   frontend/src/components/auto-complete-select.tsx
//   frontend/src/features/channels/components/channels-action-dialog.tsx
// 注意事项: UI primitives 与调度隔离；真实 portal、焦点和 cmdk 键盘派发必须由隔离 DOM 验收。
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { createRequire } from 'node:module';
import test from 'node:test';
import ts from 'typescript';

const require = createRequire(import.meta.url);
const flat = (node) => !node || typeof node !== 'object' ? [] : [node, ...[node.props?.children].flat(Infinity).flatMap(flat)];
const options = [{ label: 'Friendly model', value: 'provider/model-42' }, { label: 'Unavailable model', value: 'disabled-model', disabled: true }];
function componentHarness(path, name, props) {
  const source = readFileSync(new URL(path, import.meta.url), 'utf8');
  const ast = ts.createSourceFile(path, source, ts.ScriptTarget.Latest, true, ts.ScriptKind.TSX);
  const body = ast.statements.filter((node) => !ts.isImportDeclaration(node)).map((node) => node.getText(ast)).join('\n');
  let cursor = 0;
  const slots = [];
  const deps = {
    useState: (value) => { const index = cursor++; if (!(index in slots)) slots[index] = value; return [slots[index], (next) => { slots[index] = next; }]; },
    useMemo: (fn) => fn(), useEffect: () => {}, cn: (...classes) => classes.filter(Boolean).join(' '),
    CommandPrimitive: { Input: 'PrimitiveInput', Loading: 'PrimitiveLoading' },
  };
  for (const primitive of ['IconLoader', 'Check', 'ChevronDown', 'Command', 'CommandEmpty', 'CommandGroup', 'CommandInput', 'CommandItem', 'CommandList', 'FormControl', 'Popover', 'PopoverContent', 'PopoverTrigger', 'Select', 'SelectContent', 'SelectItem', 'SelectTrigger', 'SelectValue', 'Input', 'PopoverAnchor', 'Skeleton', 'TruncatedText']) deps[primitive] = primitive;
  const exports = {};
  const output = ts.transpileModule(body, { compilerOptions: { module: ts.ModuleKind.CommonJS, jsx: ts.JsxEmit.ReactJSX, target: ts.ScriptTarget.ES2023 } }).outputText;
  new Function(...Object.keys(deps), 'exports', 'require', output)(...Object.values(deps), exports, require);
  return { render: (overrides = {}) => { cursor = 0; return exports[name]({ ...props, ...overrides }); } };
}
const selectHarness = (props = {}) => componentHarness('../../../components/select-dropdown.tsx', 'SearchableSelectDropdown', { items: options, defaultValue: options[0].value, ...props });
const byType = (tree, type) => flat(tree).find((node) => node.type === type);
const rows = (tree) => flat(tree).filter((node) => node.type === 'CommandItem');

test('retained model selector searches label and value case-insensitively and displays a real empty state', () => {
  const h = selectHarness({ emptyMessage: 'fixture-empty' });
  for (const query of ['Friendly', 'MODEL-42', ' provider/model-42 ']) {
    byType(h.render(), 'CommandInput').props.onValueChange(query);
    assert.deepEqual(rows(h.render()).map((node) => node.props.value), ['provider/model-42']);
  }
  byType(h.render(), 'CommandInput').props.onValueChange('no-such-model');
  const tree = h.render();
  assert.deepEqual(rows(tree), []);
  assert.equal(byType(tree, 'CommandEmpty').props.children, 'fixture-empty');
});

test('selector passes disabled entries to cmdk, uses non-submit combobox, closes and clears after listed selection', () => {
  const changes = [];
  const h = selectHarness({ onValueChange: (value) => changes.push(value) });
  const tree = h.render();
  const trigger = byType(tree, 'button');
  assert.equal(trigger.props.type, 'button');
  assert.equal(trigger.props.role, 'combobox');
  assert.equal(rows(tree)[1].props.disabled, true);
  byType(tree, 'Popover').props.onOpenChange(true);
  rows(h.render())[0].props.onSelect();
  assert.deepEqual(changes, ['provider/model-42']);
  assert.equal(byType(h.render(), 'Popover').props.open, false);
  assert.equal(byType(h.render(), 'CommandInput').props.value, '');
  assert.equal(byType(tree, 'Command').props.shouldFilter, false);
});

test('unknown controlled selection stays untouched; loading and disabled state keep their existing form semantics', () => {
  const changes = [];
  const h = selectHarness({ defaultValue: 'legacy-unknown', isControlled: true, placeholder: 'Choose fixture', onValueChange: (value) => changes.push(value), disabled: true });
  let tree = h.render();
  assert.equal(byType(tree, 'button').props.disabled, true);
  assert.equal(byType(tree, 'button').props.children[0].props.children, 'Choose fixture');
  assert.deepEqual(changes, []);
  tree = h.render({ isPending: true });
  assert.equal(rows(tree).length, 1);
  assert.equal(rows(tree)[0].props.disabled, true);
  assert.equal(rows(tree)[0].props.value, 'loading');
  byType(tree, 'Popover').props.onOpenChange(false);
  assert.deepEqual(changes, []);
});

test('AutoCompleteSelect production handlers enforce list membership, preserve unresolved value and forward dialog portal/a11y', () => {
  const changes = [];
  const container = { fixture: 'dialog-container' };
  const h = componentHarness('../../../components/auto-complete-select.tsx', 'AutoCompleteSelect', {
    selectedValue: 'legacy-unknown', items: options, onSelectedValueChange: (value) => changes.push(value),
    portalContainer: container, inputProps: { id: 'model-field', 'aria-invalid': true, 'aria-describedby': 'model-help' },
  });
  let tree = h.render();
  byType(tree, 'CommandItem').props.onSelect('unlisted-free-form');
  assert.deepEqual(changes, []);
  byType(tree, 'PrimitiveInput').props.onBlur({ relatedTarget: null });
  assert.deepEqual(changes, []);
  assert.equal(byType(tree, 'PopoverContent').props.container, container);
  assert.equal(byType(tree, 'Input').props.id, 'model-field');
  assert.equal(byType(tree, 'Input').props['aria-describedby'], 'model-help');
  byType(tree, 'PrimitiveInput').props.onKeyDown({ key: 'ArrowDown' });
  assert.equal(byType(h.render(), 'Popover').props.open, true);
  byType(h.render(), 'PrimitiveInput').props.onKeyDown({ key: 'Escape' });
  assert.equal(byType(h.render(), 'Popover').props.open, false);
});

test('real render proves replacement would lose value search and disabled option semantics', () => {
  const changes = [];
  const h = componentHarness('../../../components/auto-complete-select.tsx', 'AutoCompleteSelect', { selectedValue: '', items: options, onSelectedValueChange: (value) => changes.push(value) });
  const before = h.render();
  assert.equal(rows(before)[1].props.disabled, undefined);
  rows(before)[1].props.onSelect('disabled-model');
  assert.deepEqual(changes, ['disabled-model']);
  byType(h.render(), 'PrimitiveInput').props.onValueChange('model-42');
  assert.deepEqual(rows(h.render()), []);
  byType(h.render(), 'PrimitiveInput').props.onValueChange('Friendly');
  assert.equal(rows(h.render()).length, 1);
});
