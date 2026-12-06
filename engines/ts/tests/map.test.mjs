// Map<K, V> and ReadonlyMap<K, V> parameters derive arbitraries from K and V instead of failing INCONCLUSIVE (a2dlc-map).
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { existsSync, readFileSync, writeFileSync } from 'node:fs';
import path from 'node:path';
import { ENGINE, tree } from './helpers.mjs';

function diff(baseFiles, candFiles, changed, budget = { examples: 30 }) {
  const io = tree();
  writeFileSync(path.join(io, 'request.json'), JSON.stringify({
    schema_version: 1, base_ref: 'a'.repeat(40), operation: 'diff', base_dir: tree(baseFiles), candidate_dir: tree(candFiles),
    changed_files: changed, budget, generators_override: null,
  }));
  const r = spawnSync(process.execPath, ['--import', 'tsx', path.join(ENGINE, 'input.mjs')], {
    cwd: ENGINE, env: { ...process.env, A2DLC_IO: io }, encoding: 'utf-8', timeout: 120_000,
  });
  const responsePath = path.join(io, 'response.json');
  assert.ok(existsSync(responsePath), `no response.json (status ${r.status}): ${r.stderr}`);
  const response = JSON.parse(readFileSync(responsePath, 'utf-8'));
  const byName = Object.fromEntries(response.targets.map((t) => [t.target.split('::')[1], t]));
  return { status: r.status, response, byName };
}

test('Map and ReadonlyMap parameters derive arbitraries and detect equivalence or divergence', () => {
  const base = {
    'store.ts': [
      'export interface AppOptions { store: Map<string, number>; }',
      'export function countKeys(m: Map<string, number>): number { return m.size; }',
      'export function sumValues(m: ReadonlyMap<string, number>): number { let s = 0; for (const v of m.values()) s += v; return s; }',
      'export function lookup(opts: AppOptions, key: string): number { return opts.store.get(key) ?? -1; }',
      '',
    ].join('\n'),
  };
  const cand = {
    'store.ts': [
      'export interface AppOptions { store: Map<string, number>; }',
      'export function countKeys(m: Map<string, number>): number { return [...m.keys()].length; }',
      'export function sumValues(m: ReadonlyMap<string, number>): number { return [...m.values()].reduce((a, b) => a + b, 0) + 1; }',
      'export function lookup(opts: AppOptions, key: string): number { return opts.store.has(key) ? (opts.store.get(key) as number) : -1; }',
      '',
    ].join('\n'),
  };
  const { status, response, byName } = diff(base, cand, ['store.ts']);
  assert.equal(status, 0);
  assert.equal(response.error, null);
  assert.equal(byName.countKeys.verdict, 'PASS', `expected PASS for countKeys, got ${JSON.stringify(byName.countKeys)}`);
  assert.equal(byName.lookup.verdict, 'PASS', `expected PASS for lookup with nested Map, got ${JSON.stringify(byName.lookup)}`);
  assert.equal(byName.sumValues.verdict, 'FAIL', `expected FAIL for sumValues, got ${JSON.stringify(byName.sumValues)}`);
  assert.match(byName.sumValues.counterexample.args, /__map/);
});
