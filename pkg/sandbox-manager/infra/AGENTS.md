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
- Express Build selection facts and delivery requests in business terms.
  Concrete implementations resolve native artifacts and runtime setup.
- For example, expose whether a Build can be delivered as a neutral fact.
  Let the backend verify the stored checkpoint and its ownership during delivery.
- Run the [sandbox layering check](../../../AGENTS.md#sandbox-layering-check)
  after changing these boundaries.
