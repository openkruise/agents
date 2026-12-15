# Reroute virtual interface traffic in Sandbox Pods

Traffic from a guest enters the Pod through a virtual interface. Agentio's
`-k` option treats that traffic as outbound. The controller can reuse one
`traffic-proxy` template across Sandboxes with different interface names by
setting this option when it generates each Pod.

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

The injected `agentio-init` container receives `["-k", "tap0,tap1"]` as two
arguments. The controller replaces the value of an existing `-k` in the
template.

## Annotation precedence

The controller reads only these two Agentio annotations. The first key
takes precedence even when its value is explicitly empty.

1. `traffic.sidecar.agentio.kruise.io/reroute-virtual-interfaces`
2. `traffic.sidecar.agentio.kruise.io/kubevirt-interfaces`

Without a matching annotation, the template keeps its original arguments.
Only the container named `agentio-init` in the `traffic-proxy` template is affected.
Existing Pods and the all-in-one runtime retain their configuration.

## Validation

Before injecting `agentio-init`, the controller checks only the selected
annotation. Each nonempty comma-separated entry must fit in 15 bytes and
cannot be `.` or `..` or contain ASCII whitespace, `/`, `:` or NUL.
The controller preserves the original list, including empty entries and
prefix patterns such as `tap+` for iptables and `tap*` for nftables.

An invalid entry stops Pod generation. The Sandbox event identifies the
annotation and the offending entry.
