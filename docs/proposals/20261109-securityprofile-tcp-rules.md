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
entries and a required `action`, either `Allow` or `Deny`. A rule matches if any
entry matches both the destination address and port. An empty entry matches
all destinations.

Each entry combines addresses from four optional lists. The destination can
match an address from any list.

- `cidrs` accepts IPv4 and IPv6 addresses and networks. A single address is
  equivalent to an IPv4 `/32` or IPv6 `/128` prefix. Consumers validate the syntax.
- `fqdns` uses the IP addresses that DNS returns for exact names. Other names
  that share these addresses can also match. Use application rules to check
  the HTTP host or TLS SNI.
- `services` includes each Service's primary ClusterIP and EndpointSlice IPs.
  The namespace defaults to the profile's namespace or the root namespace for
  a GlobalSecurityProfile.
- `workloads` selects Pod IPs by namespace and labels.

An entry without address conditions matches any address. A configured target
that resolves to no addresses contributes nothing to either an Allow or a Deny
rule. If no configured target yields an address, the entry matches nothing.
An omitted or empty `ports` list matches any port. Otherwise the destination
port must appear in the list. Service port mappings do not change this check.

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

## Example with dynamic destinations

The following rules allow connections on port 5432 to a database Service,
matching Pods, or the current DNS addresses of `db.example.com`.

```yaml
tcpRules:
- name: allow-databases
  match:
  - services:
    - name: database
    workloads:
    - namespace: data
      selector:
        app: postgres
    fqdns: ["db.example.com"]
    ports: [5432]
  action: Allow
- name: deny-rest
  match: [{}]
  action: Deny
```

If DNS returns no addresses, the Service and Pod addresses can still match.
If all three lists yield no addresses, evaluation continues to `deny-rest`.

## Compatibility and scope

Profiles that use only `cidrs` and `ports` retain their existing behavior.
Sandbox annotations continue to support only these two TCP match fields.
The gateway enforces the rules. TrafficPolicy behavior stays the same.

Update the CRDs and consumers before using dynamic destinations. An older
schema can drop unknown fields and an older consumer can ignore them. Either
can leave an entry with no address conditions, which matches any address.
