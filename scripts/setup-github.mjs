import { execFileSync } from 'node:child_process';

const repo = execFileSync('gh', ['repo', 'view', '--json', 'nameWithOwner', '--jq', '.nameWithOwner'], {
  encoding: 'utf8',
}).trim();
if (!/^(mstrhakr|audplexus)\/audplexus$/i.test(repo)) {
  throw new Error(`Unexpected repository ${repo}; refusing to change GitHub settings.`);
}
const args = process.argv.slice(2);
if (args.length > 1 || (args.length === 1 && args[0] !== '--apply')) {
  throw new Error('Usage: node scripts/setup-github.mjs [--apply]');
}
const apply = args[0] === '--apply';
const api = `repos/${repo}`;
const get = path => JSON.parse(execFileSync('gh', ['api', path], { encoding: 'utf8' }));
const request = (method, path, body) => {
  execFileSync('gh', ['api', '--method', method, path, '--input', '-', '--silent'], {
    input: JSON.stringify(body),
    stdio: ['pipe', 'inherit', 'inherit'],
  });
};

const repository = get(api);
if (!repository.permissions?.admin) throw new Error(`Admin permission required for ${repo}`);
const rulesets = JSON.parse(execFileSync('gh', ['api', `${api}/rulesets?per_page=100`, '--paginate', '--slurp'], {
  encoding: 'utf8',
})).flat();
if (rulesets.some(rule => rule.name === 'Protected main')) {
  throw new Error('A ruleset named "Protected main" already exists; inspect it rather than overwriting it.');
}

const settings = {
  allow_merge_commit: false,
  allow_rebase_merge: false,
  allow_squash_merge: true,
  delete_branch_on_merge: true,
};
const ruleset = {
  name: 'Protected main',
  target: 'branch',
  enforcement: 'active',
  bypass_actors: [],
  conditions: { ref_name: { include: ['~DEFAULT_BRANCH'], exclude: [] } },
  rules: [
    { type: 'deletion' },
    { type: 'non_fast_forward' },
    { type: 'required_linear_history' },
    {
      type: 'pull_request',
      parameters: {
        required_approving_review_count: 0,
        dismiss_stale_reviews_on_push: true,
        require_code_owner_review: false,
        require_last_push_approval: false,
        required_review_thread_resolution: true,
      },
    },
    {
      type: 'required_status_checks',
      parameters: {
        strict_required_status_checks_policy: true,
        required_status_checks: [{ context: 'CI gate', integration_id: 15368 }],
      },
    },
  ],
};

console.log(JSON.stringify({ repository: repo, defaultBranch: repository.default_branch, settings, ruleset }, null, 2));
if (!apply) {
  console.log('Dry run only. Review and merge the CI gate, verify it succeeds, then rename the default branch to main before using --apply.');
} else {
  if (repository.default_branch !== 'main') throw new Error('The default branch must be main before applying settings.');
  if (Object.keys(settings).some(key => typeof repository[key] !== 'boolean')) {
    throw new Error('Cannot read existing merge settings for rollback; refusing to apply changes.');
  }
  const branch = get(`${api}/branches/main`);
  const checks = get(`${api}/commits/${branch.commit.sha}/check-runs?check_name=CI%20gate&filter=latest&per_page=100`);
  if (!checks.check_runs.some(check =>
    check.name === 'CI gate' && check.app?.id === 15368 &&
    check.status === 'completed' && check.conclusion === 'success'
  )) {
    throw new Error('The current main commit must have a successful GitHub Actions CI gate.');
  }
  request('PATCH', api, settings);
  try {
    request('POST', `${api}/rulesets`, ruleset);
  } catch (error) {
    const previousSettings = Object.fromEntries(Object.keys(settings).map(key => [key, repository[key]]));
    try {
      request('PATCH', api, previousSettings);
    } catch (rollbackError) {
      throw new AggregateError([error, rollbackError], 'Ruleset creation and settings rollback failed. Inspect the rulesets and restore repository merge settings manually.');
    }
    throw new Error('Ruleset creation failed; previous merge settings were restored. Inspect rulesets before retrying.', { cause: error });
  }
  console.log('Merge settings and branch ruleset applied. Verify them in GitHub.');
}
