# Optional seccomp experiment for the weekly reporter

This Linux amd64 lab adds a second seccomp filter to the reporter launched
by the [sandbox example](../README.md). The normal example still uses the
container runtime's default profile. This launcher checks its starting
privileges, loads the extra filter, checks inheritance in a child, then
executes the reporting script. The filter applies only to that process tree.
An independent exec or a different container can have different restrictions.

## Verify locally

On Linux amd64 with Go 1.26 or later, run the synthetic filter test.

```shell
go test -mod=readonly -count=1 -run '^TestWeeklyPolicy$' .
```

The test evaluates 21 denied and four allowed syscall numbers in a BPF
interpreter. The sandbox experiment probes only `memfd_create` with an
empty anonymous file. The runtime may already deny that call.

## Render the experiment

First [prepare the proxy and policy](../README.md#prepare-the-proxy-and-policy).
Run the command below from `examples/openshell/process`. Pass the rendered
directory first and a new directory second. The renderer uses Go, gzip,
shasum, jq and kubectl. The kubectl client dry-run may need access to
API discovery for the Sandbox kinds.

```shell
GOTOOLCHAIN=go1.27.1 GOFLAGS=-buildvcs=false bash render.sh "$work/weekly" "$work/restricted"
```

The renderer computes the SHA-256 digest of the local executable and
includes it in the startup command. The reporter verifies the decompressed
binary against that value before executing it.

Use a fresh isolated test namespace named `openshell-reports`. Keep the
origin and policy ConfigMap from the parent example. Create `guard.json`
before `restricted.json`, which replaces the original SandboxSet and claim
manifests. The reporter runs [report.sh](report.sh) once. The Pod uses
`restartPolicy: Never` so the reporter does not repeat the requests after
it exits. Check the reporter logs for `REPORT_COMPLETE` and the origin for
exactly two weekly reads. The expected HTTP sequence is 200, 403, 403, 200.

Keep the entry point, template and mounted files under operator control.
The executable is staged on a writable volume for this experiment.
The launcher does not mediate other entry points or enforce OpenShell
filesystem rules. Remove the isolated resources after testing.
