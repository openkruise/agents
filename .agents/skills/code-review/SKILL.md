---
name: code-review
description: Perform local code reviews for every OpenKruise Agents pull request, including Go, tests, configuration, documentation, and skills. Check quality, security, and Kubernetes operator best practices, report Critical Issues and Warnings, and verify their resolution. Use after changes, before submitting a PR, or when asked to review code.
---

# Code Review

Review OpenKruise Agents changes as a senior Go engineer specializing in Kubernetes operator development.
Follow the AI Code Review Policy in `CONTRIBUTING.md` and applicable `AGENTS.md` instructions.

## Project Context

OpenKruise Agents is a CNCF subproject managing AI agent sandbox workloads on Kubernetes:
- **API Group**: `agents.kruise.io/v1alpha1`
- **Components**: agent-sandbox-controller, sandbox-manager, sandbox-gateway, agent-runtime
- **Framework**: controller-runtime, Kubebuilder
- **Tech Stack**: Go, Envoy, connectrpc, Prometheus

## Workflow

1. Run `git diff <base>...<head>` to see the complete PR diff
2. Identify modified files and focus review scope
3. Check code against project conventions
4. Verify error handling and logging patterns
5. Validate Kubernetes/operator patterns
6. Check test coverage and quality
7. Organize findings by priority

## Review Checklist

### General Style
- [ ] Apache 2.0 license header present (from `hack/boilerplate.go.txt`)
- [ ] Follows Effective Go and standard Go idioms
- [ ] `gofmt` and `goimports` compliant
- [ ] Max cyclomatic complexity ≤ 32

### Doc Style

Write for an intelligent but low-context reader. Avoid mannered prose.

Make messages self-contained for a reader who has not seen your tool calls, reasoning, or the files you opened.
Put the key points first, then provide the context needed to understand them. Introduce references and ideas
before relying on them.

Write mostly in the style of ASD-STE100 Simplified Technical English: plain words, clear full sentences, short
sentences, one idea per sentence, active voice, and consistent terminology. Do not use terms or abbreviations
invented during the work. Keep related ideas in flowing paragraphs and use bullets for separate items. Leave
out unnecessary detail.

### Code Readability
- [ ] Clear names, simple control flow, and focused responsibilities make the code easy to understand
- [ ] No TOCTOU over-defense; skip double checks when a later authoritative check exists and the security model holds

### Operability
- [ ] Clear logs, errors, configuration, and recovery behavior make the code easy to operate and troubleshoot

### Error Handling
- [ ] No ignored errors (always check `err`)
- [ ] Uses `client.IgnoreNotFound(err)` for acceptable not-found cases
- [ ] Uses `errors.IsNotFound()` / `errors.IsAlreadyExists()` for K8s errors
- [ ] Uses `errors.As()` / `errors.Is()` for error classification (no type assertions)
- [ ] No `panic` for business errors (only for unrecoverable startup failures)

### Logging
- [ ] Controller layer: `logf.FromContext(ctx)`
- [ ] Manager layer: `klog.FromContext(ctx)`
- [ ] Structured logging with key-value pairs (no `fmt.Println`)
- [ ] Context via `.WithValues(key, value)`
- [ ] Debug logs use `.V(logs.DebugLogLevel)`

### Kubernetes/Operator Patterns
- [ ] Proper controller-runtime patterns
- [ ] Correct CRD type definitions in `api/v1alpha1/`
- [ ] Proper use of `Expectations` for slow informer cache issues
- [ ] No stale informer reads after an apiserver write; use the object returned by the write for follow-up writes or critical judgements
- [ ] `ctx.Done()` checks in retry/long-running operations
- [ ] Proper retry logic before returning errors

### Generated Files (DO NOT EDIT)
- [ ] `client/` - run `make generate` instead
- [ ] `proto/` - run `make generate` instead
- [ ] `config/crd/` - run `make manifests` instead
- [ ] `api/v1alpha1/zz_generated.deepcopy.go` - run `make generate` instead

### Testing
- [ ] Table-driven tests with descriptive `name` fields
- [ ] Target ≥80% unit test coverage
- [ ] Uses shared test helpers
- [ ] Reference test methods in same directory for best practices

### Security
- [ ] No exposed secrets or API keys
- [ ] Input validation implemented
- [ ] Proper RBAC configurations

## Output Format

Write every section of the review report in the same style specified in Doc Style above.

### Change Summary

Provide this section **before** any issue listing. It must contain:

1. **What changed** — One-paragraph description of the purpose and scope of the changes.
2. **Why** — The motivation: bug fix, feature, refactor, performance, etc. Reference any related issue or proposal if apparent.
3. **Affected modules & external behavior** — List the components (controller, sandbox-manager, gateway, runtime, webhook, etc.) and any CRDs, APIs, or user-facing behaviors impacted. Note whether the change is backward-compatible.
4. **Recommended reading order** — Numbered list of files (with key diff hunks) in the order that most efficiently reveals the design and implementation intent. Start from the entry point or type definition, then follow the call chain or data flow. Format:
   - `1. path/to/file.go` — brief reason (e.g., "new CRD field definition", "core reconciliation logic change", "test for the new behavior")

### Critical Issues (Must Fix)
- **Location**: `file.go:line`
- **Issue**: Clear description
- **Why**: Explanation of the problem
- **Fix**: Specific recommendation with code example

### Warnings (Must Resolve)
- **Location**: `file.go:line`
- **Issue**: Description
- **Recommendation**: How to improve

### Suggestions (Consider Improving)
- Best practice recommendations
- Performance or maintainability improvements

### Positive Findings
- Highlight well-implemented patterns
- Good test coverage
- Clean error handling

## Constraints

**MUST DO:**
- Scope findings to the intended changes; read related unchanged files only for context
- Provide specific line references
- Include code examples for code fixes and concrete replacement text for documentation fixes
- Check generated files warning
- State explicitly whether any Critical Issues or Warnings remain unresolved

**MUST NOT DO:**
- Edit production code during review
- Suggest modifications to generated files
- Ignore error handling issues
- Skip license header checks
