// Compare application diagnostics against fixed HEAD entirely in memory. The
// baseline removes only deprecated baseUrl so TS6 can check the same source.
import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import path from 'node:path';
import test from 'node:test';
import ts from 'typescript';

const frontend = path.resolve(import.meta.dirname, '../..');
const root = path.dirname(frontend);
const base = '8cc2c58e24104e6259180f4f872216c8ef77dd4b';
const changedSource = [
  'frontend/src/components/quota-badges.tsx',
  'frontend/src/components/claude-reset-credits.tsx',
  'frontend/src/features/system/data/quotas.ts',
  'frontend/src/features/channels/components/channels-action-dialog.tsx',
  'frontend/src/features/channels/utils/quota-routing-status.ts',
];
// These files have no fixed-HEAD counterpart and are only imported by the
// current implementation. Do not typecheck them against the old quota types.
const addedSource = new Set([
  'frontend/src/components/use-quota-reset.ts',
  'frontend/src/components/quota-subscriptions.tsx',
  'frontend/src/features/system/data/quota-subscriptions.ts',
].map(file => path.resolve(root, file).toLowerCase()));
const baseline = new Map(changedSource.map((file) => [path.resolve(root, file).toLowerCase(),
  execFileSync('git', ['show', `${base}:${file}`], { cwd: root, encoding: 'utf8' })]));
const config = ts.readConfigFile(path.join(frontend, 'tsconfig.app.json'), ts.sys.readFile);
assert.equal(config.error, undefined);
const parsed = ts.parseJsonConfigFileContent(config.config, ts.sys, frontend);
assert.deepEqual(parsed.errors, []);

function check(old) {
  const host = ts.createCompilerHost(parsed.options);
  const originalRead = host.readFile;
  if (old) host.readFile = (file) => baseline.get(path.resolve(file).toLowerCase()) ?? originalRead(file);
  const files = old ? parsed.fileNames.filter(file => !addedSource.has(path.resolve(file).toLowerCase())) : parsed.fileNames;
  const program = ts.createProgram(files, parsed.options, host);
  return ts.getPreEmitDiagnostics(program);
}
function groups(diagnostics) {
  const result = {};
  for (const diagnostic of diagnostics) {
    const file = diagnostic.file ? path.relative(frontend, diagnostic.file.fileName).replaceAll('\\', '/') : '<config>';
    const key = `${file} TS${diagnostic.code}`;
    result[key] = (result[key] ?? 0) + 1;
  }
  return result;
}

test('quota adaptations add no application diagnostic groups against fixed source baseline', () => {
  const before = check(true);
  const after = check(false);
  const beforeGroups = groups(before), afterGroups = groups(after);
  const delta = [...new Set([...Object.keys(beforeGroups), ...Object.keys(afterGroups)])]
    .flatMap((key) => (beforeGroups[key] ?? 0) === (afterGroups[key] ?? 0) ? [] :
      [{ key, baseline: beforeGroups[key] ?? 0, current: afterGroups[key] ?? 0 }]);
  console.log(JSON.stringify({ baselineDiagnostics: before.length, currentDiagnostics: after.length,
    baselineFiles: new Set(before.map((d) => d.file?.fileName)).size,
    currentFiles: new Set(after.map((d) => d.file?.fileName)).size, delta }));
  assert.deepEqual(delta.filter((entry) => entry.current > entry.baseline), []);
  assert.equal(after.some((d) => d.code === 5101), false);
});
