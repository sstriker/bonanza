local workflows_template = import 'tools/github_workflows/workflows_template.libsonnet';

// Persist Bazel's repository cache across runs, so that external
// dependencies are not downloaded again for every run. Downloads from
// third-party hosts occasionally fail (e.g., with HTTP 429), which would
// otherwise fail the build. The cache is content addressed, so restoring
// a stale one is safe: Bazel verifies the checksums of what it uses.
// Runs on pull requests restore caches created by runs on main.
local repositoryCacheSteps = [
  {
    // Written to the user's .bazelrc, as the lint job checks that the
    // workspace is left unmodified.
    name: 'Use a persistent Bazel repository cache',
    run: 'echo "common --repository_cache=${RUNNER_TEMP//\\\\//}/bazel-repository-cache" >> ~/.bazelrc',
    shell: 'bash',
  },
  {
    name: 'Restore Bazel repository cache',
    uses: 'actions/cache@v4',
    with: {
      path: '${{ runner.temp }}/bazel-repository-cache',
      key: "bazel-repository-cache-${{ runner.os }}-${{ hashFiles('MODULE.bazel.lock') }}",
      'restore-keys': 'bazel-repository-cache-${{ runner.os }}-',
    },
  },
];

// Steps shared by the jobs for bonanza_github_actions_credential_helper.
local credentialHelperSetupSteps = [
  {
    name: 'Check out source code',
    uses: 'actions/checkout@v1',
  },
] + repositoryCacheSteps + [
  {
    name: 'Installing Bazel',
    run: 'v=$(cat .bazelversion) && curl -L https://github.com/bazelbuild/bazel/releases/download/${v}/bazel-${v}-linux-x86_64 > ~/bazel && chmod +x ~/bazel && echo ~ >> ${GITHUB_PATH}',
    shell: 'bash',
  },
];

// Checks that bonanza_credential_service accepts the OpenID Connect
// tokens of GitHub Actions jobs, as obtained through
// bonanza_github_actions_credential_helper, and that host policies can
// check their claims. This requires the "id-token: write" permission,
// which is why this job is only part of the main workflow.
local credentialHelperJob = {
  name: 'github_actions_credential_helper',
  'runs-on': 'ubuntu-latest',
  permissions: {
    contents: 'read',
    'id-token': 'write',
  },
  steps: credentialHelperSetupSteps + [
    {
      name: "Download GitHub's JSON Web Key Set",
      run: 'curl -fsSL https://token.actions.githubusercontent.com/.well-known/jwks > "${RUNNER_TEMP}/github_jwks.json"',
      shell: 'bash',
    },
    {
      name: 'Test bonanza_github_actions_credential_helper',
      run: 'bazel test --test_output=errors --test_env=ACTIONS_ID_TOKEN_REQUEST_TOKEN --test_env=ACTIONS_ID_TOKEN_REQUEST_URL --test_env=BONANZA_GITHUB_JWKS="${RUNNER_TEMP}/github_jwks.json" --test_env=GITHUB_REPOSITORY //pkg/credentials/githubactions/integrationtest:integrationtest_test',
      shell: 'bash',
    },
  ],
};

// Pull requests lack the "id-token: write" permission, so the test can
// only be built there. As it is tagged manual, it is otherwise not
// built at all before it runs as part of the main workflow.
local credentialHelperBuildJob = {
  name: 'github_actions_credential_helper',
  'runs-on': 'ubuntu-latest',
  steps: credentialHelperSetupSteps + [
    {
      name: 'Build test of bonanza_github_actions_credential_helper',
      run: 'bazel build //pkg/credentials/githubactions/integrationtest:integrationtest_test',
      shell: 'bash',
    },
  ],
};

workflows_template.getWorkflows(
  [
    'bonanza_bazel',
    'bonanza_browser',
    'bonanza_builder',
    'bonanza_fetcher',
    'bonanza_graph_analyzer',
    'bonanza_scheduler',
    'bonanza_storage_frontend',
    'bonanza_storage_shard',
    'bonanza_worker',
  ],
  [
    'bonanza_browser:bonanza_browser',
    'bonanza_builder:bonanza_builder',
    'bonanza_fetcher:bonanza_fetcher',
    'bonanza_graph_analyzer:bonanza_graph_analyzer',
    'bonanza_scheduler:bonanza_scheduler',
    'bonanza_storage_frontend:bonanza_storage_frontend',
    'bonanza_storage_shard:bonanza_storage_shard',
    'bonanza_worker:bonanza_worker',
  ],
  setupSteps=repositoryCacheSteps,
) + {
  'main.yaml'+: {
    jobs+: {
      github_actions_credential_helper: credentialHelperJob,
    },
  },
  'pull-requests.yaml'+: {
    jobs+: {
      github_actions_credential_helper: credentialHelperBuildJob,
    },
  },
}
