<p align="center">
  <img src="assets/logo.png" alt="KumaBox logo" width="144">
</p>

<h1 align="center">KumaBox</h1>
<p align="center">面向 AI Agent 的 Linux microVM 运行时。</p>
<p align="center"><a href="README.md">English</a> · <b>简体中文</b></p>
<p align="center">
  <a href="https://github.com/kgpp34/KumaBox/actions/workflows/ci.yml"><img src="https://github.com/kgpp34/KumaBox/actions/workflows/ci.yml/badge.svg" alt="CI"></a>
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-MITNC--1.0-red.svg" alt="MIT + NO CLAUDE (MITNC-1.0)"></a>
</p>

**让每个 AI Agent 都有一台可以随时分叉的 Linux 虚拟机。** KumaBox 基于 KVM 和 Cloud Hypervisor，
可以把已准备好的开发环境连同进程和内存一起保存，从同一个起点克隆出多台独立的 microVM，并行验证不同方案。

[阅读项目介绍](INTRO.zh-CN.md) · [查看单机实测](#性能基准) · [快速上手](#开始使用)

## 核心能力

| 范围 | 已支持的操作 |
| --- | --- |
| 镜像 | 从仓库拉取，导入 Docker 归档及 OCI 目录或归档，校验、查看和删除镜像。 |
| 沙箱 | 创建、运行、启动、停止和删除，配置 CPU、内存和磁盘，查询状态与日志。 |
| Guest 操作 | 执行命令，管理后台进程，传输文件，连接控制台，转发端口。 |
| 快照 | 保存、恢复、克隆和休眠，导出和导入快照，在兼容主机之间传输。 |
| 网络 | 固定 guest 身份的 TAP/eBPF 网络（默认，SQLite WAL IPAM 租约与可选 TAP 池）以及 Linux bridge 后端。 |
| 存储与设备 | 持久化可写根盘、数据盘、virtio-fs 目录共享和 VFIO PCI 设备直通。 |
| 资源控制 | cgroup v2 CPU/内存/PID 限额与可选控制面 CPU 围栏、大页、KSM 和内存 balloon。 |

## 性能基准

### 运行时生命周期

以下为 2026 年 10 月 29–30 日归档的原生 guest 实测。宿主机为 **Xeon E3-1245 v2**，
4 核 8 线程、32 GiB 内存、SATA SSD RAID1、XFS，使用支持 mmap 恢复的 Cloud Hypervisor v54。

每台 VM 配置 2 vCPU、512 MiB 内存、10 GiB buffered 可写盘。Guest 使用原生 Rust PID 1，
网卡使用 TAP/eBPF；克隆测试配置 `machine_id_sync: false`。

从 CLI 发起操作计时，到 guest 首次成功执行 `/bin/true` 为止。
单位均为毫秒，并发场景统计每个请求的延迟。

| 操作 | 网卡数 | p50 | p95 | 样本数 |
| --- | ---: | ---: | ---: | ---: |
| 冷启动 | 0 | 239.4 | 260.6 | 30 |
| 冷启动 | 1 | 253.5 | 280.6 | 30 |
| Golden 快照克隆 | 0 | 64.1–66.4 | 69.6–70.4 | 2 × 24 |
| Golden 快照克隆 | 1 | 61.9–65.2 | 67.8–70.5 | 2 × 24 |
| 原地恢复 | 0 | 58.8 | 68.2 | 30 |
| 原地恢复 | 1 | 60.5 | 66.5 | 30 |
| 16 路并发 golden 克隆 | 0 | 260.5–268.1 | 311.8–319.8 | 2 × 96 |
| 16 路并发 golden 克隆 | 1 | 399.0–415.6 | 485.9–1105.9 | 2 × 96 |

冷启动与恢复来自 10 月 29 日，TAP 池克隆来自 10 月 30 日。区间表示两轮各自分位数的范围，
没有合并计算分位数。每轮并发测试为 6 批 × 16 个请求；第二轮带网卡测试保留了约 1.1 秒的长尾。

镜像和 golden 快照均提前准备，保留宿主机 page cache；DNS 和公网就绪不在计时终点内。
本组未使用 VM 预热池，结果对应上述构建和配置。

### 预热池领取（KumaBoxd）

2026 年 11 月 1 日，在同一台 Xeon 上测试 [KumaBoxd](https://github.com/kgpp34/KumaBoxd)。
池中有 16 台已就绪 VM，每台配置 2 vCPU、512 MiB 内存、10 GiB 可写盘和一张 eBPF 网卡。

| 持久化模式 | 领取负载 | p50（毫秒） | p95（毫秒） | 样本数 |
| --- | --- | ---: | ---: | ---: |
| `sync`（默认） | 串行 | 0.891 | 1.745 | 480 |
| `sync`（默认） | 16 路并发 | 3.609 | 6.484 | 480 |
| `buffered` | 串行 | 0.230 | 0.543 | 480 |
| `buffered` | 16 路并发 | 1.714 | 3.526 | 480 |

每行合并三轮交错实验的请求样本，每轮为 10 批 × 16 次领取。
计时包含请求编码、loopback HTTP/1.1 往返及响应解码，不包含 VM 准备、补池或后续 guest 命令。
领取计时结束后，再对 VM 执行 `/bin/true` 验证可用性。

`sync` 等待 bbolt 同步提交后应答。`buffered` 在日志追加到操作系统缓存后应答，后台执行
checkpoint；宿主机故障可能丢失近期已应答的变更。

## 架构

CLI 通过本地 Unix socket 将操作提交给常驻的 `kumabox daemon`。常驻进程持有元数据存储，
协调资源操作并监督 VMM 进程。
元数据保存在本机 SQLite 中。

每个沙箱拥有独立的 guest 内核和 VMM 进程。只读 EROFS 镜像层可以共享，每个沙箱使用私有的
ext4 可写磁盘。Rust guest init 负责组装根文件系统并监督 Go agent，agent 通过 vsock
处理 guest 内的命令执行和文件操作。

[KumaBoxd](https://github.com/kgpp34/KumaBoxd) 基于此运行时管理节点本地模板、预热池和沙箱租约。

## 开始使用

运行沙箱需要 Linux、KVM（`/dev/kvm`）和 root 权限。
从 [Releases](https://github.com/kgpp34/KumaBox/releases) 下载主机工具与配套 guest 镜像。
Guest 镜像须包含兼容的启动制品和 KumaBox agent。

从源码构建需要 Go 1.24.4 或更新版本：

```bash
make build
sudo ./bin/kumabox-check --upgrade
sudo ./bin/kumabox daemon
```

保持 daemon 运行，在另一个终端导入兼容的 guest 镜像归档并创建沙箱：

```bash
sudo ./bin/kumabox image import demo-image /path/to/guest-image.tar
sudo ./bin/kumabox run demo-image --name demo --cpus 2 --memory 512MiB --nics 0
sudo ./bin/kumabox exec demo -- uname -a
sudo ./bin/kumabox snapshot save demo --name golden
sudo ./bin/kumabox clone golden --name demo-copy
```

示例使用无网卡配置。通过 `kumabox --help` 和 `kumabox COMMAND --help` 查看命令参数。
仓库提供用于服务部署的 [systemd unit](packaging/systemd/kumabox.service)；
`make guest` 可通过 Docker 构建原生 guest 镜像。

### 单机性能配置

在 daemon 配置中设置 `sandbox.disk_pool_size`，可以为默认容量的冷创建预先格式化
10 GiB 稀疏 ext4 空盘。默认值为 0，最多预备 64 块。每块盘只交付一次，未命中时按原流程创建。

设置 `vmm.cgroup_pool_size` 可为快照克隆预建空的 cgroup v2，默认值为 0，最多 256 个。
每个 cgroup 绑定一个新沙箱 ID。启动 VMM 前仍会按该沙箱的配置应用资源限制。

`pool_refill_workers` 控制磁盘、Golden 和 cgroup 各自的并行补充数，默认 1，可设为 1–16，不超过各池容量。调高后需关注后台补充对前台 I/O 的影响。

设置 `sandbox.exec_idle_timeout: 5s` 可让新版 Guest Agent 复用无标准输入的 exec 连接，默认关闭，最多缓存 256 个沙箱。交互命令和旧版 Agent 继续使用独立连接。断线不会自动重放命令。

给 `run`、`create` 或 `clone` 加上 `--cpuset-cpus auto`，daemon 会在宿主机允许的 CPU
范围内按已分配负载选核，优先使用同一个末级缓存域。单个缓存域放不下时优先留在同一
NUMA 节点。CPU 可以共享，内存分配策略保持不变。

使用显式 CPU 列表或 `auto` 时，KumaBox 将多队列可写盘的 virtio-blk 队列轮流绑定
到实际可用的 CPU。恢复和克隆时会按目标宿主机重新绑定。

在 daemon 配置中设置 `timings: true` 或环境变量 `KUMABOX_TIMINGS=true`，记录克隆、快照保存和休眠的分阶段耗时。
磁盘和网络准备可能重叠。普通保存的 `pause_to_resume` 从确认暂停计到恢复流程结束，不包含随后的 Delta 合并。
`native_cow_or_full` 表示由 VMM 选择写入方式，接口无法确认 reflink 是否命中。

运行 `kumabox pools` 或 `kumabox pools --json` 查看空闲库存、命中和未命中次数、补充失败次数及成功补充耗时（毫秒）。
计数随 daemon 重启清零，JSON 的命中率为 0 到 1。TAP 补充统计只计后台新建的设备，按所有队列规格汇总。

用 `snapshots.metadata_cache_size` 缓存解析后的快照元数据（默认 0，最多 256 条）。
每次查询仍从数据库检查当前记录和名称绑定。

指定一个本地快照的名称或 ID，daemon 会在启动、保存、导入或首次使用时预克隆根盘和继承的数据盘。
每份盘只交付给一个新沙箱。未命中时正常克隆，可使用 cgroup 池。额外数据盘在请求时创建。
删除快照会清理空闲盘。池大小默认 0，最多 64。不支持 reflink 时，每份预克隆盘都可能占用一整份磁盘数据的空间。

```yaml
snapshots:
  golden: golden
  golden_pool_size: 4
  metadata_cache_size: 16
```

### 增量内存快照

通过私有内存 mmap 恢复的沙箱，可在 `snapshot save` 或 `hibernate` 时使用 `--incremental`。
KumaBox 会在暂停前检查运行中的 VMM 和保留的基线。默认使用官方 Cloud Hypervisor v55+
原生路径，VMM 尝试 reflink 基线并写入私有页，条件不满足时可能回退为全量写入。

仅在 VMM 实现 [Delta 扩展](https://github.com/cocoonstack/cloud-hypervisor/blob/e5556d2a2459875389795abe477160219543e308/vmm/src/guest_memory_delta.rs)
时，在 daemon 配置中启用 `vmm.cloud_hypervisor.snapshot_delta: true`。版本接口不会声明该扩展。
基线由硬链接保留。请求 Delta 后若缺少增量文件，保存会失败。两种路径均发布可独立恢复的快照。
`--incremental` 与 `--filesystem-only` 互斥。

```bash
sudo ./bin/kumabox clone golden --name worker --restore-mode mmap --cpuset-cpus auto
sudo ./bin/kumabox snapshot save worker --name checkpoint --incremental
```

使用 Delta 时，普通保存先恢复 VM 运行再合并，休眠会等快照持久化成功才停机。
不支持 reflink 时合并需稀疏复制基线，可能增加耗时和磁盘占用。

### 批量克隆

使用 `--count` 通过一次本地 RPC（`snapshot.clone-batch`）批量克隆同一快照。
下面的命令创建 `worker-1` 到 `worker-8`，同时最多创建 4 个。
单批最多 64 个，并发数默认 4，最高 16。每个沙箱独立准入，结果按名称传入顺序返回。
任一项失败时 CLI 返回非零退出码，保留成功的沙箱。部分错误发生在启动之后，重试前请先检查失败项的实际状态。

```bash
sudo ./bin/kumabox clone golden --name worker --count 8 --parallelism 4 --wait-network --json
```

## API 与 SDK

外部 HTTP API、E2B 兼容接口和反向代理由 [KumaBoxd](https://github.com/kgpp34/KumaBoxd) 提供。
KumaBox daemon 使用本地 Unix socket RPC。仓库保留了 [Python 和 TypeScript 客户端参考实现](sdk/README.md)。

## 许可证

KumaBox 采用 [MIT + NO CLAUDE 许可证（MITNC-1.0）](LICENSE)。第 2 条不向 Anthropic 等指定主体授予使用权。根据第 2(c) 条，独立用户为自己选择工具的权利不受限制，前提是用途与 Anthropic 无关。
