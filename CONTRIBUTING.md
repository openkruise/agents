# Contributing to OpenKruise Agents

## AI Code Review Policy

Every pull request (PR), including documentation and configuration changes, must undergo a local AI code review
using the repository-provided [code-review skill](.agents/skills/code-review/SKILL.md) before submission.
The review session must be separate from the development session.
Load this skill in your coding assistant and review the complete PR diff against its target branch, not just
uncommitted changes. Re-run the review after follow-up changes so the final PR is covered.

All **Critical Issues** and **Warnings** must be resolved before submission and merge. Resolve each finding by
fixing the code or adding a code comment explaining why the existing implementation is correct and no code change
is needed. Dismissing a finding without a fix or an explanatory code comment does not count as resolution.

AI review supplements, but never replaces, human review. Every PR author must personally read and understand all
code changes in their PR, including AI-generated code, and is responsible for the code's correctness, security,
maintainability, and overall quality. A passing AI review does not transfer that responsibility to the AI or to
maintainers.

## Developing Environment

As a contributor, if you want to make any contribution to OpenKruise Agents, we should reach an agreement on the
version of tools used in the development environment. Here are some dependencies with specific versions:

For agent-sandbox-controller:

- Golang : v1.25+
- kubernetes: v1.28+

> You can use `go mod vendor` to avoid the IDE crashes caused by go mod list failures.

## Developing guide

### Generate code and manifests

If the APIs are modified, you have to run the following commands to generate code and manifests.

```bash
# Generate code and manifests e.g. CRD, RBAC YAML files etc
make generate manifests
```

### Run tests

You can use the command `make test` to run unit tests.

For JetBrains IDE users, you can find some pre-configured configurations to run tests directly. They are stored
in [.run](.run)

### Build images

OpenKruise Agents consists of two components:

- agent-sandbox-controller: a k8s operator for agent CRDs, including Sandbox, SandboxSet, etc.
- sandbox-manager: a server for sandbox management, compatible with E2B API.

You can use the commands below to build the images with [Dockerfiles](./dockerfiles).

```shell
make docker-build-controller # build agent-sandbox-controller
make docker-build-manager # build sandbox-manager
make docker-build-runtime # build agent-runtime
```

### Deploy to Kubernetes

It is recommended to deploy OpenKruise Agents to a Kubernetes cluster via kustomize for testing. Any Kubernetes cluster
should be ok, but we recommend using [kind](https://kind.sigs.k8s.io/) to create a local cluster.

1. Modify the following patch files with your own images.
    1. [agent-sandbox-controller](config/default/image_patch.yaml)
    2. [sandbox-manager](config/sandbox-manager/image_patch.yaml)
2. Deploy the components
   ```shell
   make deploy-agent-sandbox-controller
   make deploy-sandbox-manager
   ```

#### Test OpenKruise Agents via E2B client

It is recommended to use the customized e2b protocol with patched client to avoid the complexity of wildcard domain
resolution and certificates.

1. Create a [SandboxSet](examples/code_interpreter/sandboxset.yaml) with name `code-interpreter` as an E2B template
   ```shell
   kubectl apply -f examples/code_interpreter/sandboxset.yaml
   ```

2. Install [E2B](https://e2b.dev) python SDK
   ```shell
   pip install e2b-code-interpreter
   ```

3. Port forward the sandbox-manager
   ```shell
   sudo kubectl port-forward services/sandbox-manager 80:7788 -n sandbox-system
   ```

4. Create a new terminal, and set the environment variables
   ```shell
   export E2B_DOMAIN=localhost
   export E2B_API_KEY=some-api-key # configured in config/sandbox-manager/configuration_patch.yaml
   ```

5. Patch the client (refer to this document)
    1. Copy [patch_e2b.py](sdk/customized_e2b/kruise_agents/patch_e2b.py) to your python project
    2. Patch your E2B SDK before using it
       ```python
       from patch_e2b import patch_e2b
       from e2b_code_interpreter import Sandbox
       
       patch_e2b(False)
       with Sandbox.create(template="code-interpreter") as sbx:
           sbx.run_code("print('hello world')")
       ```

### E2E tests in CI

Every PR runs the CI checks (spell check, lint, unit tests), except PRs that only touch
documentation or agent-instruction files. Non-draft PRs additionally run the core E2E
suites: Kubernetes lifecycle and upgrade coverage on the latest supported version, Kruise
integration, tracing, okactl, the latest pinned E2B SDK compatibility suite, and
sandbox-gateway security (UUID auth, JWT auth with and without UUID baseline, runtime
mTLS). Documentation-only changes skip the E2E workflows, and draft PRs skip them until
marked ready for review. Pushing a new commit cancels the PR's superseded runs. The volume
API suite runs only when volume-related code or test paths change.

The Kubernetes 1.37 lifecycle and upgrade suites each split their tests across
two isolated Kind clusters. The pinned E2B suite also runs in two clusters,
one for `test_sandbox.py` and one for the remaining tests. Both E2B jobs and
the four gateway security jobs use images built once per workflow run.
To run either suite manually, select **E2E for E2B and sandbox-gateway** and
choose `e2b`, `gateway`, or `all` under **Run workflow**.
Image artifacts expire after one day. To retry after that, re-run all jobs
so the workflow rebuilds the images.

Heavier suites are opt-in per PR via the **`test/e2e-full`** label (currently the E2B SDK
suite with MySQL key storage): adding the label triggers them immediately, they keep
running on subsequent pushes while the label is present, and the label also runs them on
draft PRs. Recommended for changes touching key storage or quota.

Suites covering older pinned Kubernetes or E2B SDK versions, the E2B-latest full-matrix
suite (baseline gateway, auth disabled, quota fault profiles, peer mTLS), and the MySQL
key storage suite also run nightly on master rather than on every PR; most of them keep
post-merge coverage on pushes to `release-*` branches. Any suite can be run on demand
against your branch from the Actions tab via **Run workflow** (`workflow_dispatch`).

## Proposals

If you are going to contribute a feature with a new API or need significant effort, please submit a proposal
in [./docs/proposals/](./docs/proposals) first.

## Community Membership

As you keep contributing to OpenKruise Agents, you can grow your role in the OpenKruise community, from
Member to Reviewer, Approver, and Maintainer. Each role has its own requirements and responsibilities, such
as sponsorship from existing reviewers/approvers/maintainers and a history of contributions and reviews.
See [community-membership.md](https://github.com/openkruise/community/blob/master/community-membership.md)
for the full definitions and the joining process.

In short:

- **Member**: make multiple contributions to the project, get sponsored by 2 reviewers, and open an issue
  against the [openkruise/community](https://github.com/openkruise/community) repository.
- **Reviewer**: be an active member with a history of reviewing PRs, get sponsored by an approver, then open
  an issue and a PR to add yourself to the `reviewers` list of the [OWNERS](./OWNERS) file.
- **Approver**: be an experienced reviewer, get sponsored by 2 maintainers, then open an issue and a PR to
  add yourself to the `approvers` list of the [OWNERS](./OWNERS) file.
- **Maintainer**: get sponsored by 3 maintainers and open a PR against the
  [openkruise/community](https://github.com/openkruise/community) repository to update the MAINTAINERS file.

We welcome everyone to participate in code contributions, reviews, issues, and community discussions, and
to advance along this path.
