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
documentation (`docs/**`, `**/*.md`) or agent instructions (`.agents/**`, `AGENTS.md`).
Non-draft PRs additionally run the Kubernetes E2E suites (1.37 / upgrade-1.37, Kruise
integration, tracing, okactl), the
[E2B SDK v2.10.0 / e2b v2.51.0](.github/workflows/e2e-e2b-2.51.0.yaml) compatibility suite,
and the [sandbox-gateway security](.github/workflows/e2e-sandbox-gateway-security.yaml)
suite (UUID auth, JWT auth with and without UUID baseline, runtime mTLS).
Documentation-only changes (`docs/**`, `**/*.md`, `examples/**`, `.agents/**`) skip the E2E
workflows, and draft PRs skip them until marked ready for review. Pushing a new commit
cancels the PR's superseded runs.

The [E2B SDK with MySQL key storage](.github/workflows/e2e-e2b-mysql-latest.yaml) suite is
opt-in per PR: add the **`test/e2e-full`** label to trigger it immediately. It keeps running
on subsequent pushes while the label is present, and the label also runs it on draft PRs.
Recommended for changes touching key storage or quota.

The older pinned-version suites run nightly on master and on pushes to `release-*` branches,
not on PRs: [E2E-1.32](.github/workflows/e2e-1.32.yaml) (05:00 UTC),
[E2E-1.35](.github/workflows/e2e-1.35.yaml) (05:30 UTC), and
[E2B SDK v2.7.0 / e2b v2.24.0](.github/workflows/e2e-e2b-2.24.0.yaml) (03:00 UTC). The MySQL
key storage suite also runs nightly at 04:00 UTC. The 1.32/1.35 upgrade suites run nightly
at 02:00 UTC.
The [E2B-latest suite](.github/workflows/e2e-e2b-latest.yaml) (baseline
gateway, auth disabled, quota fault profiles, peer mTLS) runs nightly at 02:00 UTC only; to run
its full matrix against your branch before merging, use **Run workflow** on that workflow's
Actions page. Any suite can be run on demand from the Actions tab via
**Run workflow** (`workflow_dispatch`).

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
