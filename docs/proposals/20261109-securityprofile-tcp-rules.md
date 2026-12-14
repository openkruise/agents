# SecurityProfile TCP destination rules

## Motivation

A domain allowlist in `SecurityProfile.spec.rules` cannot decide the fate of raw
TCP or TLS connections without matching SNI. Requiring a second TrafficPolicy
with duplicated FQDN exceptions makes this common configuration difficult to
maintain, particularly for wildcard domains and changing DNS answers.

Add `spec.tcpRules` to SecurityProfile and GlobalSecurityProfile so application
rules and gateway destination authorization can be configured in one resource.
TrafficPolicy keeps its sandbox-side execution point and existing ingress,
egress, and UDP semantics.

## API and evaluation

`tcpRules` is an ordered list of named rules. Each rule has one or more `match`
entries and a required `action`, either `Allow` or `Deny`. Match entries are ORed;
CIDRs and ports within an entry are ANDed, with entries within each field ORed.
Omitted CIDRs or ports match any address or port. An empty match entry matches
all destinations.

1. Select applicable profiles using their existing namespace, selector, and
   priority ordering. Both rule chains follow that same profile order.
2. Within each profile evaluate applicable application rules first. HTTP
   `block`, `proxy` and `bypass` and explicit TLS `Passthrough` and `Deny`
   skip remaining `tcpRules`.
3. Otherwise evaluate that profile's TCP rules. The first matching TCP rule
   ends evaluation across profiles. If none matches, continue to the next
   profile. If no profile makes a decision, the default is allow.

HTTP requests forwarded without an upstream proxy, including those after
gateway TLS termination, use the resolved forwarding IP and port after any
non-terminal request modifications. Raw TCP and unmatched TLS with valid SNI
use the original destination. The native gateway rejects inspected TLS with
missing or malformed SNI and closes connections on protocol detection timeout.
For non-HTTP traffic after TLS termination, the gateway resolves the outer SNI
and checks the resulting IP and original port against the full TCP chain.
A statically configured endpoint keeps its original address.

Direct TLS Passthrough retains earlier profiles' restrictions on the resolved
destination. HTTP Proxy and TLS Passthrough with Proxy skip remaining TCP
rules for both the proxy and the origin. Earlier terminal denials still stand.
Independent platform restrictions still apply to the gateway's dial address.

## Example: permit selected HTTPS requests in an IPv4 deployment

```yaml
apiVersion: agents.kruise.io/v1alpha1
kind: SecurityProfile
metadata:
  name: selected-https
  namespace: demo
spec:
  selector:
    matchLabels:
      app: sandbox
  rules:
  - name: allow-api
    match:
    - domains: ["api.example.com", "*.trusted.example.com"]
      schemes: [https]
      ports: [443]
    actions:
      bypass: true
  - name: deny-other-http
    match:
    - domains: ["*"]
    actions:
      block:
        statusCode: 403
  tcpRules:
  - name: deny-other-ipv4
    match:
    - cidrs: ["0.0.0.0/0"]
    action: Deny
```

The TCP catch-all denies remaining IPv4 connections, including unmatched TLS
with valid SNI. Explicitly permitted HTTPS requests skip it.

## Compatibility and scope

The new field is optional; profiles without TCP rules retain their existing
behavior. Action values follow existing capitalized Kubernetes API enums.
This change adds Go types, generated schemas, and documentation only. Enforcement
is provided by a supporting gateway implementation. It adds no Sandbox field,
annotation, controller behavior, or TrafficPolicy changes.

`tcpRules.match.cidrs` accepts individual IPv4/IPv6 addresses as well as CIDRs. A single address is equivalent to an IPv4 `/32` or IPv6 `/128` prefix. Address syntax is validated by gateway consumers; the CRD preserves both forms without a CIDR-only format constraint.
