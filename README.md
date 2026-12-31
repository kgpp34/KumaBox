<p align="center">
  <img src="assets/logo.png" alt="KumaBox logo" width="144">
</p>

<p align="center">A Linux microVM runtime for AI agents.</p>
<p align="center"><b>English</b> · <a href="README.zh-CN.md">简体中文</a></p>
<p align="center">
  <a href="https://github.com/kgpp34/KumaBox/actions/workflows/ci.yml"><img src="https://github.com/kgpp34/KumaBox/actions/workflows/ci.yml/badge.svg" alt="CI"></a>
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-MITNC--1.0-red.svg" alt="MIT + NO CLAUDE (MITNC-1.0)"></a>
</p>

KumaBox runs agent workloads in KVM-isolated microVMs backed by Cloud Hypervisor.
It manages images, sandbox lifecycle, guest operations, networking, storage and
snapshots on a single host, through a CLI and HTTP API.

## Capabilities

| Area | Supported operations |
| --- | --- |
| Images | Pull from registries; import Docker archives and OCI layouts or archives; verify, inspect and remove images. |
| Sandboxes | Create, run, start, stop and remove; configure CPU, memory and storage; query state and logs. |
| Guest operations | Execute commands, manage background processes, transfer files, attach a console and forward ports. |
| Snapshots | Save, restore, clone and hibernate; export and import snapshots for transfer between compatible hosts. |
| Networking | TAP/eBPF networking (default) with fixed guest identity, SQLite WAL IPAM leases and optional TAP pooling; Linux bridge backend. |
| Storage and devices | Persistent writable root disks, data disks, virtio-fs directory sharing and VFIO PCI passthrough. |
| Resources | cgroup v2 CPU/memory/PIDs containment with optional parent CPU fence, hugepages, KSM and memory ballooning. |

## Benchmarks

### Runtime lifecycle

Archived native-guest measurements from October 29–30, 2026, on a **Xeon
E3-1245 v2** (4 cores / 8 threads, 32 GiB RAM, SATA SSD RAID1, XFS), using
Cloud Hypervisor v54 with mmap restore.

Each VM has 2 vCPUs, 512 MiB RAM and a 10 GiB buffered writable disk. The guest
uses the native Rust PID 1 profile; NIC tests use TAP/eBPF. Clone tests use
`machine_id_sync: false`.

Latency runs from CLI invocation to the first successful guest `/bin/true`.
All values are in milliseconds; concurrent rows report per-request latency.

| Operation | NICs | p50 | p95 | Samples |
| --- | ---: | ---: | ---: | ---: |
| Cold boot | 0 | 239.4 | 260.6 | 30 |
| Cold boot | 1 | 253.5 | 280.6 | 30 |
| Golden snapshot clone | 0 | 64.1–66.4 | 69.6–70.4 | 2 × 24 |
| Golden snapshot clone | 1 | 61.9–65.2 | 67.8–70.5 | 2 × 24 |
| In-place restore | 0 | 58.8 | 68.2 | 30 |
| In-place restore | 1 | 60.5 | 66.5 | 30 |
| 16 concurrent golden clones | 0 | 260.5–268.1 | 311.8–319.8 | 2 × 96 |
| 16 concurrent golden clones | 1 | 399.0–415.6 | 485.9–1105.9 | 2 × 96 |

Cold boot and restore results are from October 29; TAP-pool clone results are
from October 30. Ranges show the separate percentiles from two runs, not pooled
percentiles. Each concurrent run contains six batches of 16 requests.

Images and golden snapshots were prepared beforehand. Host page cache was kept
warm; DNS/Internet readiness is outside the timing endpoint. No VM warm pool was
used. These measurements describe the stated builds and configuration.

### Warm-pool claims (KumaBoxd)

On November 1, 2026, [KumaBoxd](https://github.com/kgpp34/KumaBoxd) was measured
on the same Xeon host, with 16 ready VMs, each with 2 vCPUs, 512 MiB RAM, a
10 GiB writable disk and one eBPF NIC.

| Durability | Claim load | p50 (ms) | p95 (ms) | Samples |
| --- | --- | ---: | ---: | ---: |
| `sync` (default) | Serial | 0.891 | 1.745 | 480 |
| `sync` (default) | 16 concurrent | 3.609 | 6.484 | 480 |
| `buffered` | Serial | 0.230 | 0.543 | 480 |
| `buffered` | 16 concurrent | 1.714 | 3.526 | 480 |

Each row pools requests from three interleaved rounds of 10 batches × 16 claims.
Timing includes request encoding, loopback HTTP/1.1 and response decoding.
VM preparation, refill and subsequent guest commands are outside this endpoint;
claimed VMs were checked with `/bin/true` after claim timing stopped.

`sync` acknowledges a synchronous bbolt commit. `buffered` acknowledges a journal
append to the OS cache and checkpoints asynchronously; host failure can lose
recently acknowledged changes.

## Architecture

CLI commands submit operations to a resident `kumabox daemon` over a local Unix
socket. The daemon owns the metadata store, coordinates resource operations and
supervises VMM processes. Metadata is stored locally in SQLite.

Each sandbox has a dedicated guest kernel and VMM process. Read-only EROFS image
layers are shared; each sandbox has a private writable ext4 disk. The Rust guest
init assembles the root filesystem and supervises the Go agent, which handles
guest commands and file operations over vsock.

[KumaBoxd](https://github.com/kgpp34/KumaBoxd) builds on this runtime to manage
node-local templates, warm pools and sandbox leases.

## Getting started

Running sandboxes requires Linux, KVM (`/dev/kvm`) and root privileges. Download
host tools and the matching guest image from
[Releases](https://github.com/kgpp34/KumaBox/releases).
Guest images must include compatible boot artifacts and the KumaBox agent.

To build from source, use Go 1.24.4 or newer:

```bash
make build
sudo ./bin/kumabox-check --upgrade
sudo ./bin/kumabox daemon
```

With the daemon running, import a compatible guest image archive in another
terminal and create a sandbox:

```bash
sudo ./bin/kumabox image import demo-image /path/to/guest-image.tar
sudo ./bin/kumabox run demo-image --name demo --cpus 2 --memory 512MiB --nics 0
sudo ./bin/kumabox exec demo -- uname -a
sudo ./bin/kumabox snapshot save demo --name golden
sudo ./bin/kumabox clone golden --name demo-copy
```

The example runs without networking. Use `kumabox --help` and
`kumabox COMMAND --help` for command options. A
[systemd unit](packaging/systemd/kumabox.service) is included for service deployment;
`make guest` builds the native guest image using Docker.

### Single-host tuning

Set `sandbox.disk_pool_size` in the daemon configuration to preformat up to 64
blank 10 GiB sparse ext4 disks for default-size cold creates. The default is 0.
Each disk goes to one sandbox only. A miss uses normal foreground creation.

Set `vmm.cgroup_pool_size` to precreate up to 256 empty cgroup v2 scopes for
snapshot clones. The default is 0. Each scope has a fresh sandbox ID. The daemon
still applies all workload limits before starting the VMM.

Set `pool_refill_workers` (default 1, range 1–16) to refill disk, golden and cgroup pools concurrently within each pool. Each pool caps workers at its capacity. Higher settings can compete with foreground I/O.

Set `sandbox.exec_idle_timeout: 5s` to reuse non-interactive exec connections with an updated guest agent (default off, up to 256 guests). Interactive commands and legacy agents use dedicated connections. Failed commands are never replayed.

Pass `--cpuset-cpus auto` to `run`, `create` or `clone` for load-aware placement
within the effective host CPU set. The daemon prefers one shared last-level cache,
then one NUMA node, then multiple nodes. CPUs can be shared. This policy does
not bind guest memory.

With an explicit CPU list or `auto`, KumaBox distributes writable virtio-blk
queues across the effective CPUs for multi-queue disks. Restore and clone
recompute queue affinity on the destination host.

Set `timings: true` in the daemon config (or `KUMABOX_TIMINGS=true`) to log
clone, snapshot save and hibernate phases. Disk and network times can overlap.
`pause_to_resume` measures from pause confirmation through resume recovery,
excluding a subsequent Delta merge. `native_cow_or_full` means the monitor
chooses its write strategy. The API does not report reflink success.

Run `kumabox pools` or `kumabox pools --json` to inspect idle inventory, eligible
hits and misses, refill failures and successful refill latency in milliseconds.
Counters reset at daemon restart. JSON hit rates are fractions between 0 and 1.
TAP refill metrics count newly prepared background devices across queue shapes.

Set `snapshots.metadata_cache_size` to cache up to 256 decoded snapshots
(default 0). Every lookup still checks current catalog bytes and name bindings.

Use one local snapshot name or ID to preclone its writable root and inherited
data disks in the background. The daemon starts filling on startup, save,
import or first use. Each disk set is assigned once to a fresh ID. On a miss,
clone proceeds normally and can use the cgroup pool. New data disks are created
on demand. Deletion drains idle disks. The default size is 0, the maximum 64.
Without reflinks each slot may require a separate copy of the disk data.

```yaml
snapshots:
  golden: golden
  golden_pool_size: 4
  metadata_cache_size: 16
```

### Incremental memory capture

Use `--incremental` with `snapshot save` or `hibernate` after private mmap
restore. KumaBox checks the running VMM and retained base before pausing.
Cloud Hypervisor v55+ automatically attempts to reflink the base and write
private pages. It can fall back to writing all guest memory.

Only for a build implementing [Delta](https://github.com/cocoonstack/cloud-hypervisor/blob/e5556d2a2459875389795abe477160219543e308/vmm/src/guest_memory_delta.rs),
set `vmm.cloud_hypervisor.snapshot_delta: true` in the daemon configuration.
This extension is not advertised by the version API. It requires a retained
hard link to the base and fails if the monitor omits the requested delta.
Both paths publish independent snapshots. The flag excludes `--filesystem-only`.

```bash
sudo ./bin/kumabox clone golden --name worker --restore-mode mmap --cpuset-cpus auto
sudo ./bin/kumabox snapshot save worker --name checkpoint --incremental
```

With Delta, save resumes the guest before merging changes into a private copy.
Hibernate waits for a durable snapshot before stopping. Without reflinks,
making the private copy can increase latency and disk usage.

### Batch cloning

Use `--count` to clone a snapshot in one local RPC (`snapshot.clone-batch`).
The following command creates `worker-1` through `worker-8`, at most four at a time.
A batch supports 1–64 names. Parallelism defaults to 4 and is capped at 16.
Each sandbox passes admission separately. Results follow the input order.
If any item fails the CLI exits nonzero and keeps successful clones. Inspect
failed names before retrying because an error can occur after launch.

```bash
sudo ./bin/kumabox clone golden --name worker --count 8 --parallelism 4 --wait-network --json
```

## API and SDKs

External HTTP APIs, E2B compatibility, and reverse proxying are owned by
[KumaBoxd](https://github.com/kgpp34/KumaBoxd) on top of `kumabox daemon`'s
local HTTP/2 Unix-socket RPC (`/rpc/v1/`). Reference client libraries remain in
[sdk/](sdk/README.md).

## License

KumaBox is distributed under the [MIT + NO CLAUDE License (MITNC-1.0)](LICENSE). Section 2 excludes Anthropic and other defined parties. Section 2(c) preserves independent users’ choice of tools for their own non-Anthropic purposes.
