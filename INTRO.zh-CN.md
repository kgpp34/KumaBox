# KumaBox

## 让每个 AI Agent 都有一台可以随时分叉的 Linux 虚拟机

一个编程 Agent 定位到了一条失败的测试。它有三种修复思路，想同时验证。

用 **KumaBox**，它可以在故障现场保存一份快照，从同一刻克隆出三台独立的 microVM。三条分支带着相同的代码、依赖、进程和内存状态开始工作，各自在私有磁盘上改代码、编译、跑测试。一次实验升级了依赖，另两次仍能保留原来的环境。

**Git 让代码可以分支。KumaBox 让运行中的机器也可以分支。**

[KumaBox](https://github.com/kgpp34/KumaBox) 是一个面向 AI Agent 的 Linux microVM 运行时，采用 [MITNC-1.0 许可证](LICENSE)。它把 KVM 硬件虚拟化、快照克隆和 Agent 执行接口放在同一台宿主机上，适合构建编程助手、自动化评测系统和需要并行探索的智能体应用。

## 从克隆请求到第一条命令，约 62 毫秒

在一台 **4 核 8 线程、32 GiB 内存** 的 Xeon 服务器上，KumaBox 从预先准备好的 Golden 快照克隆一台带网卡的 Linux microVM，最快一轮的中位耗时为 **61.9 ms**。计时从发起 CLI 请求开始，一直到新虚拟机成功执行第一条 `/bin/true` 命令。测试没有使用预先运行的 VM 池。

| 单机串行操作 | P50 | P95 |
| --- | ---: | ---: |
| 从镜像冷启动，1 张网卡 | 253.5 ms | 280.6 ms |
| 从 Golden 快照克隆，1 张网卡 | 61.9–65.2 ms | 67.8–70.5 ms |
| 原地恢复，1 张网卡 | 60.5 ms | 66.5 ms |

在这个场景里，**从快照克隆到可执行命令，耗时约为冷启动的四分之一**。对于需要反复初始化同一套工具链的 Agent，可以先把依赖安装、索引构建和服务启动做一次，再把就绪的环境交给后续任务。

## 一次准备，多条执行路径

假设 `dev` 是一台已经准备好代码和工具链的沙箱。保存当前状态后，两条实验分支就可以各自运行。

```bash
kumabox snapshot save dev --name before-fix
kumabox clone before-fix --name fix-a
kumabox clone before-fix --name fix-b
kumabox exec fix-a -- uname -a
kumabox exec fix-b -- uname -a
```

- **并行试错**。每个沙箱有独立的 guest 内核、VMM 进程和可写磁盘。只读镜像层可以共享，兼容的内存快照支持写时复制恢复。
- **随时接手**。Agent 可以执行命令、打开交互终端、管理后台进程、监听文件变化和转发端口。任务等待人工确认时，可以休眠并释放运行资源，之后再恢复现场。
- **复现实验**。把失败现场保存为快照，交给另一轮 Agent 或开发者排查。完整快照可以导出并在兼容的宿主机上导入。外部数据库和远端服务需要单独管理。

## 把单机的每一毫秒用在执行上

KumaBox 基于 Cloud Hypervisor 和 KVM。宿主机上，常驻 daemon 协调镜像、磁盘、网络和快照，通过 SQLite 持久化生命周期状态。虚拟机内，Rust PID 1 组装根文件系统并监督 Go Agent，后者通过 vsock 接收命令和文件操作。即使沙箱没有网卡，宿主机仍可以驱动任务执行。

克隆时，KumaBox 可以并行准备磁盘和网络，提前创建 TAP、cgroup 和 Golden 快照的私有磁盘副本。运行时，调度器可在宿主机允许的 CPU 范围内按末级缓存和 NUMA 拓扑选核，并为多队列可写盘分配 CPU。运维人员可以直接查看池命中率和分阶段耗时，判断时间花在了哪里。

需要向上层应用提供模板、预热池、租约或外部 HTTP API 时，可以组合使用 [KumaBoxd](https://github.com/kgpp34/KumaBoxd)。

---

**测试条件**　数据来自 [2026 年 10 月归档基准](README.zh-CN.md#运行时生命周期)。宿主机为 Xeon E3-1245 v2、SATA SSD RAID1、XFS，使用支持 mmap 的 Cloud Hypervisor v54。每台 VM 配置 2 vCPU、512 MiB 内存、10 GiB 可写盘和一张 TAP/eBPF 网卡。克隆关闭同步 machine ID 更新，使用 TAP 池，保留宿主机页缓存。冷启动和原地恢复各 30 个样本，克隆两轮各 24 个样本。区间为两轮分位数的范围。计时不含镜像和模板准备，也不代表公网就绪。上述数字不包含近期新增的预克隆盘、选核和快照优化的收益。

[开始使用](README.zh-CN.md#开始使用) · [源代码](https://github.com/kgpp34/KumaBox) · [发布版本](https://github.com/kgpp34/KumaBox/releases)
