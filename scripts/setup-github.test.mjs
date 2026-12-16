import { test } from 'node:test';
import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { delimiter, join, resolve } from 'node:path';

const script = resolve('scripts/setup-github.mjs');
const fakeGh = `#!/usr/bin/env node
const fs = require('node:fs');
const args = process.argv.slice(2);
const path = args[1];
if (args[0] === 'repo') {
  console.log(process.env.GH_TEST_REPO || 'mstrhakr/audplexus');
} else if (args.includes('--method')) {
  const body = JSON.parse(fs.readFileSync(0, 'utf8'));
  fs.appendFileSync(process.env.GH_TEST_LOG, JSON.stringify({ args, body }) + '\\n');
  if ((args.includes('POST') && process.env.GH_TEST_FAIL_POST === 'true') ||
      (args.includes('PATCH') && body.allow_merge_commit === true && process.env.GH_TEST_FAIL_ROLLBACK === 'true')) {
    process.exit(1);
  }
} else if (/^repos\\/(mstrhakr|audplexus)\\/audplexus$/i.test(path)) {
  console.log(JSON.stringify({
    permissions: { admin: true }, default_branch: process.env.GH_TEST_BRANCH,
    allow_merge_commit: true, allow_rebase_merge: true, allow_squash_merge: true, delete_branch_on_merge: false,
  }));
} else if (path.includes('/rulesets?')) {
  console.log(process.env.GH_TEST_RULES || '[[]]');
} else if (path.endsWith('/branches/main')) {
  console.log(JSON.stringify({ commit: { sha: '1234567890' } }));
} else if (path.includes('/check-runs?')) {
  console.log(JSON.stringify({ check_runs: process.env.GH_TEST_GATE === 'success'
    ? [{ name: 'CI gate', app: { id: 15368 }, status: 'completed', conclusion: 'success' }]
    : [] }));
} else {
  throw new Error('Unexpected API request: ' + path);
}
`;

function run(options = {}) {
  if (process.platform === 'win32') throw new Error('The fake gh shim is not supported on Windows.');
  const dir = mkdtempSync(join(tmpdir(), 'audplexus-github-test-'));
  const log = join(dir, 'requests');
  try {
    writeFileSync(join(dir, 'gh'), fakeGh, { mode: 0o755 });
    writeFileSync(log, '');
    const result = spawnSync(process.execPath, [script, ...(options.apply ? ['--apply'] : [])], {
      encoding: 'utf8',
      env: {
        ...process.env,
        PATH: `${dir}${delimiter}${process.env.PATH}`,
        GH_TEST_LOG: log,
        GH_TEST_BRANCH: options.branch || 'main',
        GH_TEST_GATE: options.gate || '',
        GH_TEST_RULES: options.rules || '[[]]',
        GH_TEST_REPO: options.repo || 'mstrhakr/audplexus',
        GH_TEST_FAIL_POST: String(Boolean(options.failPost)),
        GH_TEST_FAIL_ROLLBACK: String(Boolean(options.failRollback)),
      },
    });
    return { result, requests: readFileSync(log, 'utf8').trim().split('\n').filter(Boolean).map(JSON.parse) };
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
}

const skipOnWindows = { skip: process.platform === 'win32' };

test('dry run never changes repository settings', skipOnWindows, () => {
  for (const repo of ['mstrhakr/audplexus', 'Audplexus/audplexus']) {
    const { result, requests } = run({ branch: 'master', repo });
    assert.equal(result.status, 0, result.stderr);
    assert.deepEqual(requests, []);
  }
});

test('apply requires main, a successful gate, and no existing named ruleset', skipOnWindows, () => {
  for (const options of [
    { branch: 'master', gate: 'success' },
    { branch: 'main' },
    { branch: 'main', gate: 'success', rules: '[[],[{"name":"Protected main"}]]' },
    { branch: 'main', gate: 'success', repo: 'other/audplexus' },
  ]) {
    const { result, requests } = run({ ...options, apply: true });
    assert.notEqual(result.status, 0);
    assert.deepEqual(requests, []);
  }
});

test('apply creates squash-only settings and a gate-protected ruleset', skipOnWindows, () => {
  const { result, requests } = run({ apply: true, gate: 'success' });
  assert.equal(result.status, 0, result.stderr);
  assert.equal(requests.length, 2);
  assert.equal(requests[0].body.allow_merge_commit, false);
  assert.equal(requests[0].body.allow_rebase_merge, false);
  assert.equal(requests[0].body.allow_squash_merge, true);
  assert.equal(requests[1].body.name, 'Protected main');
  assert.ok(requests[1].body.rules.some(rule =>
    rule.type === 'required_status_checks' &&
    rule.parameters.required_status_checks.some(check => check.context === 'CI gate')
  ));
});

test('failed ruleset creation restores prior settings and surfaces rollback failures', skipOnWindows, () => {
  for (const failRollback of [false, true]) {
    const { result, requests } = run({ apply: true, gate: 'success', failPost: true, failRollback });
    assert.notEqual(result.status, 0);
    assert.equal(requests.length, 3);
    assert.deepEqual(requests[2].body, {
      allow_merge_commit: true,
      allow_rebase_merge: true,
      allow_squash_merge: true,
      delete_branch_on_merge: false,
    });
    assert.match(result.stderr, failRollback ? /rollback failed/ : /previous merge settings were restored/);
  }
});
