# Reroute virtual interface traffic in Sandbox Pods

The controller passes virtual interface settings to Agentio through
environment variables. Agentio treats traffic arriving on the selected
interfaces as outbound. The target depends on the injection profile.

- With a separate `traffic-proxy` runtime, the controller configures
  `agentio-init`.
- When the all-in-one container runs `traffic-proxy`, the controller
  configures `agent-runtime`. Its network initializer must support the
  same environment variables.

## Usage

Set the annotation on the Pod template in the Sandbox or the referenced
SandboxTemplate. This Sandbox spec fragment selects two interfaces.

```yaml
spec:
  runtimes:
    - name: traffic-proxy
  template:
    metadata:
      annotations:
        traffic.sidecar.agentio.kruise.io/reroute-virtual-interfaces: "tap0,tap1"
```

The controller sets `AGENTIO_REROUTE_VIRTUAL_INTERFACES=tap0,tap1`.
It replaces matching environment variables in the template and leaves
command-line arguments unchanged. Explicit proxy-init arguments such as
`-k` take precedence over environment variables.

## Docker-in-Docker bridge capture

For a Sandbox that already runs Docker-in-Docker (DinD), enable bridge TCP
capture on the Pod template. The annotation configures the selected
`traffic-proxy` runtime. It does not start Docker or select a runtime.

```yaml
spec:
  runtimes:
    - name: traffic-proxy
  template:
    metadata:
      annotations:
        traffic.sidecar.agentio.kruise.io/dind: "true"
```

Both profiles receive the following environment variables by default.

```text
AGENTIO_REROUTE_VIRTUAL_INTERFACES=docker0,br-*
AGENTIO_NATIVE_NFTABLES=true
AGENTIO_PRESERVE_VIRTUAL_INTERFACE_LOCAL_TRAFFIC=true
```

Agentio treats TCP from these bridges as outbound. Connections to the Pod
itself or routed through a selected bridge stay local. Docker's isolation
rules still apply. The controller leaves DNS, UDP policy and NAT OUTPUT
priority unchanged. Use a proxy-init image that supports the local traffic
flag and native nftables with FIB support.

If `dind` is absent or `"false"`, the controller keeps the existing capture
settings and still processes any explicit interface list. Enabling Docker
alone does not change the network configuration.

## Custom interfaces

Set `traffic.sidecar.agentio.kruise.io/reroute-virtual-interfaces` to
replace the entire default list. For example, use `"docker0,br-*,lab-*"`
to include custom bridges. Select only trusted local interfaces. In shared
clusters, restrict who can set this annotation.

Without an explicit list, DinD selects `docker0,br-*`.
With DinD off and no interface annotation, the template stays unchanged.
Existing Pods stay unchanged. The controller skips a separate
`traffic-proxy` template that omits `agentio-init`.

## Validation

The controller checks the selected interface list before injection.
Each nonempty comma-separated entry must fit in 15 bytes and
cannot be `.` or `..` or contain ASCII whitespace, `/`, `:` or NUL.
The controller preserves the original list, including empty entries and
prefix patterns such as `tap+` for iptables and `tap*` for nftables.

With DinD enabled, the controller also requires at least one nonempty
entry. Failed controller checks stop Pod generation. Agentio validates
the interface pattern syntax at startup. For example, a wildcard without
a prefix causes network initialization to fail.
