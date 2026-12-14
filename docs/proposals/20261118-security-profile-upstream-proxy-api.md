# SecurityProfile upstream proxy API

Add only `actions.proxy.url` to the shared SecurityProfile and
GlobalSecurityProfile rule actions object:

```yaml
actions:
  proxy:
    url: https://proxy.example:443
```

`Proxy *ProxyAction` is optional; `ProxyAction.URL string` is required.
The URL accepts HTTP and HTTPS with an explicit port in 1–65535,
a DNS name, IPv4, or bracketed IPv6 host, and an optional root slash.
Userinfo, business paths, queries, fragments, and special values such as
direct/default are rejected. No proxy registry, default route, credentials,
or Sandbox inline proxy field is introduced. The previously declared SOCKS5
scheme is removed; configurations using it must migrate to HTTP/HTTPS proxy
endpoints before adopting the updated API.

HTTP Proxy may coexist with other HTTP actions except Block.
Explicit TLS Passthrough may instead combine with Proxy for a
connection-level CONNECT tunnel, as specified in the
[TLS action proposal](20261026-securityprofile-tls-action.md).
HTTP actions run in order until a terminal decision. Block comes first,
followed by MCPToolPolicy, HeaderManipulation, HTTPCallout, TokenTransformation,
Proxy and finally Bypass. Audit runs asynchronously.
Proxy selects egress, preserves earlier mutations and skips all remaining
HTTP rules and TCPRules across matching profiles. Earlier body checks can
still reject the request. Enabling Bypass in the same HTTP rule is redundant.

Before upgrading, move mandatory denial rules ahead of any matching Proxy.
Review every HTTP rule with Bypass, including those without Proxy. Bypass
runs last. A rule with both Block and Bypass rejects the request. MCP checks
can still deny it, and Bypass preserves earlier header and credential changes.

For HTTP Proxy and TLS Passthrough with Proxy, the gateway skips remaining
SecurityProfile TCP rules for both the proxy and the origin. Earlier terminal
denials stand. Independent gateway restrictions still apply to the proxy address.

Runtime support is separate work in agentio. For HTTP proxy rules, support normal application
HTTP/HTTPS only; HTTPS requires gateway TLS termination and real URL inspection. Explicit client
proxy requests and client CONNECT chains are unsupported; legacy CONNECT
passthrough is not this action. The proxy resolves target domains. HTTP targets
use standard absolute-form forward requests through HTTP(S) proxies; HTTPS
targets use gateway-initiated CONNECT then verified target TLS, plus outer
verified proxy TLS for HTTPS proxies. HTTP(S) must
neither send nor forward Proxy-Authorization. Proxy failures never fall back
to direct forwarding.

Profiles select Pods through their selectors; separate destination rules can
choose separate proxies for those Pods.
Domain collections, scale, and performance are outside this proposal.
HTTP and HTTPS proxy endpoints can each forward HTTP and HTTPS targets;
the proxy URL scheme controls whether the gateway-to-proxy connection uses
TLS, independently of the target scheme. This change performs no
real-environment connectivity or E2E verification.

CRD admission requires a string of 1–2048 characters with the case-insensitive
scheme prefix `^(?i:https?)://`. Consumers must parse and validate the complete
URL for both HTTP and TLS Passthrough before using it. For example,
`https://proxy.example` passes admission but lacks the required explicit port
and must fail consumer validation. CEL rejects Proxy combined with Block.
TLS action conflicts remain consumer validation.
Both profile CRDs and DeepCopy code are generated using
`make generate manifests`. Schema tests exercise both profile kinds with
OpenAPI and CEL. TLS-only action validation remains unchanged.

Deploy runtime capability before applying proxy policies; older gateways
must not silently ignore proxy actions. API generation alone does not provide
runtime enforcement. The source of truth remains agents/api; agents-api
exports it under agents/v1alpha1. Local integration can use a generated local SDK;
no publication is required for local development.
