# Sandbox Manager Infrastructure

This directory defines protocol-neutral Sandbox backend contracts.

## Local Invariants

- Extend a shared interface only for a current cross-implementation need.
- Inputs and results must not expose backend objects, clients, or caches, or
  encode API, authentication, or Manager policy.
- Keep backend-specific behavior, resilience, and repair policy in
  implementation subpackages.
- Template names and checkpoint IDs are expected to be distinct within a lookup
  scope. The lookup methods do not validate overlap between these identifiers.
- Keep observability data implementation-neutral and safe to serialize.
- Expose Build readiness and version references. Keep native artifacts in
  the backend and selection policy in Manager.
- [Check imports](../../../AGENTS.md#dependency-rules) before submitting.
