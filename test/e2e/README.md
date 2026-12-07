# Retina E2E

## Objectives

- Steps are reusable
- Steps parameters are saved to the context of the job
- Once written to the job context, the values are immutable
- Cluster resources used in code should be able to be generated to yaml for easy manual repro
- Avoid shell/ps calls wherever possible and use go libraries for typed parameters (avoid capturing error codes/stderr/stdout)

---

## Starter Example

When authoring tests, make sure to prefix the test name with `TestE2E` so that it is skipped by existing pipeline unit test framework.
For reference, see the `test-all` recipe in the root [Makefile](../../Makefile).

For sample test, please check out:
[the Retina E2E.](./scenarios/retina/drop/scenario.go)

## Sample VSCode `settings.json` for running with existing cluster

```json
"go.testFlags": [
    "-v",
    "-timeout=40m",
    "-tags=e2e",
    "-args",
    "-create-infra=false",
    "-delete-infra=false",
    "-image-namespace=retistrynamespace",
    "-image-registry=yourregistry",
    "-image-tag=yourtesttag",
],
```

### Reading Retina Perf Test Results

- All the performance related data are published as metrics to Azure App Insights. You can provide the Instrumentation Key for that as an env variable `AZURE_APP_INSIGHTS_KEY`.
- Metrics published:
  - **total_throughput**: The total amount of data successfully transferred over the network in a given time period.
  - **mean_rtt**: The average round-trip time (RTT) for packets sent over the network. [**Only TCP**]
  - **min_rtt**: The minimum round-trip time (RTT) observed for packets sent over the network. [**Only TCP**]
  - **max_rtt**: The maximum round-trip time (RTT) observed for packets sent over the network. [**Only TCP**]
  - **retransmits**: The number of packets that had to be retransmitted due to errors or loss. [**Only TCP**]
  - **jitter_ms**: The variation in packet arrival times, measured in milliseconds. [**Only UDP**]
  - **lost_packets**: The number of packets that were lost during transmission. [**Only UDP**]
  - **lost_percent**: The percentage of packets that were lost during transmission. [**Only UDP**]
  - **out_of_order**: The number of packets that arrived out of order. [**Only UDP**]
  - **host_total_cpu**: The total CPU utilization on the host machine.
  - **remote_total_cpu**: The total CPU utilization on the remote machine.
- All these metrics are published for each test case (We are running 4 as of now) with dimesntion name as `testCase`
- For each `testCase`, three sets of metrics are published under the dimension name `resultType` with values `benchmark`, `result`, and `regression`:
  - **benchmark**: Metrics collected from a baseline just after creating the cluster, used for comparison purposes. Retina is not installed at this point.
  - **result**: Metrics collected from the test run after installing Retina, representing the actual performance data.
  - **regression**: Metrics indicating any performance degradation compared to the benchmark. It is measured as percentage degradation from benchmark.

## Windows E2E

The Windows E2E runs in one cluster with a WS2022 (`win22`) and a WS2025 (`win25`) node pool, using the same multi-platform Retina image tag. Linux, Hubble and capture scenarios run once; the Windows metric scenarios run once per Windows version.

### Run order

1. The `install-ebpf-xdp` DaemonSet prepares every Windows node (see below), then the test waits for it to be ready.
2. The BPF maps are loaded and pinned.
3. **Basic phase:** `CiliumOnWindows` is set to 0, Retina is installed, each Windows node's running Retina image `os.version` is checked against its Windows build, and the HNS metrics are validated per version.
4. **Advanced phase:** `CiliumOnWindows` is set to 1, Retina is upgraded with the advanced profile, and the eBPF metrics are validated per version.
5. The BPF maps are unpinned.

Each version's metrics are checked on a pod pinned to that version's node, and the Retina agent on the same node is the one scraped.

### Running it

See [Windows E2E](../../docs/08-Contributing/02-development.md) in the development guide. The image tag must contain both Windows images, WS2025 first. `-windows-year=all` (default), `2022` or `2025` selects the versions; a single version needs a cluster with only that pool. Use disposable clusters, because the suite enables test signing and changes node drivers.

### Windows eBPF node setup

[`tools/event-writer/install-ebpf-xdp.ps1`](./tools/event-writer/install-ebpf-xdp.ps1) runs on every Windows node to prepare it for the eBPF metrics tests:

- **Both versions:** enables test signing and reboots (the test-only event writer driver is not production-signed), sets `CiliumOnWindows` to 1, and writes a ready file that the pod's readiness probe checks.
- **WS2022:** the node image has no eBPF, so the script installs the pinned eBPF 1.5.0 MSI, XDP, the VC++ runtime and `retinaebpfapi.dll`.
- **WS2025:** the node image already ships eBPF 1.5.0, XDP, the VC++ runtime and `retinaebpfapi.dll`, with the drivers disabled. The script only starts the `eBPFCore`, `NetEbpfExt`, `XDP` and `eBPFSvc` services and copies `EbpfApi.dll` to System32.

The event writer stands in for Cilium on Windows: it writes the events that Retina's `ebpfwindows` plugin reads from the pinned maps. This setup simulates Windows Cilium Networking rather than running it.

### Debugging the installer

If the `install-ebpf-xdp` pods are not ready, check their logs. The container exits non-zero and restarts when the script fails, and the node reboots once for test signing, so the previous container's logs are often the useful ones:

```bash
kubectl -n install-ebpf-xdp logs -l name=install-ebpf-xdp --previous
```

### Not covered

Windows packet capture and Windows network policy (Azure NPM is used for the Linux drop scenarios only).
