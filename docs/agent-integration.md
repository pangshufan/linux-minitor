# Agent 数据对接说明（monitor.v1）

本文面向第三方监控平台。协议定义以工程内 `protocol/monitor.proto` 为准；Go 绑定已生成，其他语言可使用该文件生成 gRPC 客户端/服务端。JSON 采集结构定义位于 `agent/metrics.go`、`agent/processes.go` 和 `agent/inventory.go`。

## 1. 接入方式

有两种方式：

1. **直接接收 Agent**：第三方实现 `monitor.v1.Monitor/Connect` 双向流式 gRPC 服务，将 Agent 的 `server` 配置到该地址。第三方负责身份校验、会话管理、持久化和在线判定。每个 Agent 当前只连接一个中心地址。
2. **通过本系统 Server API 集成**：保留现有 Agent → Server 链路，第三方使用 Server 的 HTTP API 查询主机列表、详情、历史与实时快照。无需改动 Agent，适合已有中心端和多消费者的情况。

Agent 只主动出站连接，不监听入站端口。主动查询通过已建立的流反向下发，只允许查询最新缓存和配置清单，不提供命令执行。

## 2. 传输和认证

gRPC 默认端口 `8443`，Web 默认 `127.0.0.1:8080`，可配置。

| 模式 | Agent / Server 配置 | 平台需实现 |
| --- | --- | --- |
| mTLS，默认 | 两端 `tls-enabled=true`，配置 tls-cert/tls-key/tls-ca | 验证客户端证书、可信 CA 和主机身份；Server 证书须匹配连接域名/IP |
| 明文 gRPC | 两端 `tls-enabled=false` | 使用 HTTP/2 明文传输，验证 Hello 的 host_id 格式；不具有证书主机身份绑定 |
| 可选共享 Token | 两端配置 auth-token，或 MONITOR_AUTH_TOKEN | 读取初始 gRPC metadata 的 `authorization: Bearer <token>`，校验失败拒绝连接 |

mTLS 支持 TLS 1.2 及以上。每个 Agent 证书包含 `clientAuth`，且其 URI SAN 中只允许一个主机身份 `urn:monitor:host:<host-id>`，必须与 Hello.host_id 相同。Token 可与 mTLS 叠加；明文模式中的 Token 也是明文，不能代替每主机身份校验。Token 并非 HTTP Web 密码，两套凭据独立。

`host_id` 最长 128 字符，首字符为英文字母或数字，后续允许字母、数字、`.`、`_`、`-`。同一中心只允许同一 host_id 的一个活动会话。部署多台 Agent 时必须分配不同 host_id。

本实现两端 gRPC 消息上限为 **32 MiB**；第三方至少配置一致的接收上限，并限制解析资源。JSON bytes 在原生 gRPC 绑定中直接为 UTF-8 字节；只有转换为 Protobuf JSON 表示时才使用 Base64。

## 3. 流式交互顺序

RPC 全路径：`/monitor.v1.Monitor/Connect`。

```text
Agent                               第三方接收端
  ── Connect（TLS / 明文，metadata） ──▶
  ── Hello ──────────────────────────▶  校验身份、登记会话
  ◀────────────────────────────── Ack
  ── Snapshot（已有的最新缓存） ──────▶  允许启动阶段只有清单或只有指标
  ── Heartbeat ──────────────────────▶
  ◀────────────────────────────── Ack
  ── Snapshot（每 push-interval） ────▶
  ◀──────────────────────────── Query  可随时请求缓存
  ── QueryResult ────────────────────▶  使用 request_id 对应请求
```

Hello 必须为第一条 Agent 消息，后续重复 Hello 视为协议错误。接收端需要串行写入同一流（例如使用发送队列），并持续读取。Agent 启动时采集器和连接并发运行，初始快照可能暂无指标或清单；平台应接受这种预热状态。

**Ack 在注册和每次有效 Heartbeat 后发送**，不是逐样本持久化确认。Agent 若连续超过 3 个 heartbeat-interval 未收到 Ack，会主动断开并重连。仅接收 Snapshot 而不回复心跳 Ack 将导致重连。

默认心跳 5s，中心端 offline-after 15s；自行调整时应保留调度和网络抖动余量。Server 收到有效心跳或快照更新活跃时间；流断开立即使该主机离线。TCP 仍连接不代表采集正常，应用层应区分在线和采集是否推进。

Agent 重连退避约为 0.5–30s，具有随机抖动。重连只发送当前缓存，**不重放、不补传断线历史**。

## 4. 消息定义

### Hello

| 字段 | 类型 | 含义 |
| --- | --- | --- |
| host_id | string | 稳定主机 ID |
| run_id | string | Agent 每次启动生成的 16 字节随机值，编码为 32 个十六进制字符；同一进程重连不变 |
| report_interval_ms | int64 | 推送周期，1000–86400000 ms；不等于计算窗口 |

指标去重键为 `(host_id, run_id, metrics.sample_id)`。sample_id 是本次 Agent 运行内递增序号，重启从头计数；断线后序号可能跳跃。这不是丢包重传协议。

### Heartbeat / Ack

Heartbeat.latest_sample_id 为最新采样序号（uint64），启动未有采样时为 0。序号持续推进说明采集器正在运行，即使 push-interval 很长，也不应据此认为采集停滞。Ack 是空消息。

### Snapshot

三个字段均为 UTF-8 JSON 字节，可独立缺失：

| 字段 | 内容 | 刷新 / 推送 |
| --- | --- | --- |
| metrics_json | 指标与进程快照 | 默认每 1s 刷新，每 30s 推送最新一份 |
| filesystems_json | 挂载列表与容量 | 默认每 15s 刷新，随指标推送 |
| inventory_json | 系统、硬件、块设备、LVM 清单 | 默认每 5m 刷新；首次及缓存刷新后的下一次推送、重连时携带 |

快照至少包含 metrics_json 或 inventory_json，filesystems_json 随指标携带。缺失字段代表本条消息没有携带该数据，**不代表清空之前保存的数据**。每份 JSON 都有自己的 collected_at，应分别评估新鲜度。接收端不应要求三个采集时间相同。

本系统每个定时快照只保存一份最新值，并不打包这 30 秒内所有 1 秒样本。30s 推送中的 1s 窗口依然表示最近约 1s 的资源速率，不能标为最近 30s 平均值。

### Query / QueryResult

Query.request_id 为平台生成的唯一关联 ID，Query.kind：

| 枚举 | 数值 | 返回 |
| --- | --- | --- |
| KIND_LATEST | 1 | 最新 metrics_json 和 filesystems_json |
| KIND_INVENTORY | 2 | 最新 inventory_json |
| KIND_UNSPECIFIED / 未知值 | 0 / 其他 | QueryResult.error 为 unsupported query |

Agent 原样返回 request_id。成功时有 snapshot；失败时有 error，且无 snapshot。指标或清单未就绪时返回 warming up 类错误。查询读取最新内存缓存，不会临时执行一轮新采集。第三方需自行实现超时、取消、关联表容量限制；本系统 HTTP 查询超时 3s，每主机最多 8 个待完成查询。查询结果只用于返回给调用方，本系统不把它额外插入历史。

## 5. 指标 JSON

以下为节选示例，非完整必填模板：

```json
{
  "sample_id": 42,
  "collected_at": "2026-11-08T12:00:00Z",
  "sample_interval_ms": 1002.4,
  "booted_at": "2026-11-01T00:00:00Z",
  "uptime_seconds": 648000.2,
  "load_average_1m_5m_15m": [0.2, 0.3, 0.4],
  "memory_available_source": "kernel",
  "memory_bytes": {"total": 8589934592, "available": 6442450944, "used": 2147483648},
  "gauges": {"system": {"procs_running": 2}},
  "windows": [{
    "requested_ms": 1000,
    "window_start": "2026-11-08T11:59:58.9976Z",
    "window_end": "2026-11-08T12:00:00Z",
    "elapsed_ms": 1002.4,
    "status": "ok",
    "cpu_percent": {"cpu": {"busy": 12.5, "idle": 85.5, "iowait": 2.0}},
    "rates": {
      "disk/8:0/sda": {"read_bytes": 4096.0, "write_bytes": 8192.0},
      "net/eth0": {"rx_bytes": 1024.0, "tx_bytes": 2048.0},
      "process/123/456": {"cpu_percent": 25.0, "cpu_time_ns": 250000000.0, "read_bytes": 4096.0}
    }
  }]
}
```

`collected_at`、`window_start/end` 为带时区的 RFC3339 时间，应接受小数秒与时区偏移。`sample_interval_ms` 是相邻采样的实际经过时间，首样本为 0。采集基于各接口顺序读取，不是整个系统的原子快照。

### 计算口径

- `windows[].requested_ms` 为配置窗口，`elapsed_ms` 为实际跨度。所有速率按累计计数差 / 实际秒数计算；跨重置、缺项或新进程首次出现时，相应速率字段缺失。
- 窗口 `status=insufficient_samples` 表示尚无足够样本；此时不得把缺失值渲染为 0。`status=ok` 仅代表有可计算的时间跨度，各个字段仍可能缺失。
- 基础窗口实际跨度超出配置周期的 0.5～1.5 倍时，`status=sampling_gap`，省略 CPU 与速率；非正跨度为 `invalid_interval`。附加长窗口可仍报告端点区间平均值，`sampling_gaps` 标记其中异常采样间隔的个数，不代表已保留短时峰值。
- `rate_elapsed_ms` 为各计数器组计算速率时使用的实际毫秒数；未独立计时的数据源使用窗口实际跨度。`rate_issues[group][field]` 说明缺失、重置或不连续等原因，`_source` 表示整组异常。`cpu_issue` 可报告 CPU 拓扑变化。历史接口透传这些字段，并以 `window_status` 返回窗口状态。旧版本可能不提供这些可选字段。
- windows[0] 始终为 sample-interval 的基础窗口，额外窗口按配置顺序出现；消费者应按 requested_ms 查找，避免固定第二项就是 30s。
- 整机 CPU 为 `cpu_percent.cpu.busy`，0–100%；`cpu0/cpu1/...` 为单核。busy = 100 - idle - iowait，guest 不重复计入总量。其他分类包括 user/nice/system/irq/softirq/steal。
- memory_bytes 使用字节，used = total - MemAvailable；swap_used = swap_total - swap_free。可用内存来源由 memory_available_source 标识，不应自行等同为 MemFree。
- gauges 是瞬时计数值，例如运行/阻塞进程数、已分配文件句柄、磁盘 io_in_progress、TCP established_or_close_wait。负载平均值已明确为 1/5/15 分钟内核指标，不能当作 1s CPU 使用率。

### rates 分组和单位

| 分组 / 字段 | 单位 / 含义 |
| --- | --- |
| system / ctxt, intr, processes | 次/s：上下文切换、中断、新建进程 |
| vm / 内核 vmstat 字段名 | 次/s 或页/s，保留内核字段语义，详见下文 |
| disk/major:minor/name / read_bytes, write_bytes | bytes/s，内核 512 字节扇区计数换算 |
| disk/... / reads, writes | IOPS |
| disk/... / read_time_ms, write_time_ms | 累计毫秒/s；不是直接的平均延迟或百分比 |
| disk/... / discards, flushes, discard_bytes | 丢弃/刷新次数每秒、丢弃 bytes/s；按内核接口可用性提供 |
| net/iface / rx_bytes, tx_bytes | bytes/s |
| net/iface / rx_packets, tx_packets, rx_errors, tx_errors, rx_drop, tx_drop | packets 或 events /s |
| tcp, tcpext, udp / 保留内核字段名 | 次/s，例如 RetransSegs、ListenDrops |
| psi/cpu, psi/memory, psi/io / some_stall_us, full_stall_us | 微秒/s，可除以 10000 换算压力百分比；按接口存在情况提供 |
| process/pid/start_ticks | 进程速率，见下一节 |

VM 当前采集 pgmajfault、pswpin、pswpout；pgmajfault 为 events/s，pswpin/pswpout 为 pages/s，后者需要结合宿主机页大小解释，不能直接当作 bytes/s。磁盘速率不能把底层设备、分区、dm/LV 全部相加，否则会重复统计同一 I/O。

## 6. 命名服务与进程 JSON

Agent 只采集配置中的服务。`process-services` 是包含 name、match 或 match_any、include_children 的数组；match 选择 systemd_unit、cgroup 或 executable + args_contains，match_any 用于归并多个 executable + args_contains 匹配规则，详见 README 和 configs/agent-services.example.json。未配置目标时 processes.services/items 均为空，不再默认监控所有系统进程。配置变更需重启 Agent。

`metrics_json.processes` 示例（节选）：

```json
{
  "enabled": true,
  "clock_ticks_per_second": 100,
  "lifecycle_source": "pidfd+procfs",
  "matched": 2,
  "reported": 2,
  "truncated": false,
  "matches": {"orders": 2},
  "services": [{
    "key": "service/orders",
    "name": "orders",
    "state": "running",
    "membership_source": "cgroup",
    "cgroup": "/system.slice/orders.service",
    "process_keys": ["process/123/456", "process/124/457"],
    "root_keys": ["process/123/456"],
    "process_count": 2,
    "reported_count": 2,
    "root_count": 1,
    "complete": true,
    "threads": 8,
    "rss_sum_bytes": 67108864,
    "cgroup_memory_bytes": 75497472,
    "fd_sum": 30,
    "metric_sources": {"cpu":"cgroup_v2", "io":"cgroup_v2", "memory":"cgroup_v2", "rss_sum":"procfs"},
    "observed_starts": 0,
    "observed_exits": 0,
    "observed_restarts": 0
  }],
  "items": [{
    "key": "process/124/457",
    "pid": 124,
    "ppid": 123,
    "parent_key": "process/123/456",
    "service_keys": ["service/orders"],
    "name": "worker",
    "state": "S",
    "uid": 1000,
    "threads": 4,
    "start_ticks": 457,
    "rss_bytes": 33554432,
    "virtual_bytes": 134217728,
    "memory_percent": 0.390625,
    "fd_count": 12,
    "io_counters": {"read_bytes": 4096, "write_bytes": 8192}
  }]
}
```

实际服务 key 为 `service/` + URL PathEscape(name)，例如名称 orders 的 key 是 service/orders；消费者直接使用返回的 key，不应自行根据显示名称猜测编码。示例进程明细省略了父进程。Process key 仍为 PID + start_ticks；跨主机/Agent 运行还需结合 host_id、run_id，跨系统启动可结合 inventory.system.boot_id。

### 服务归属、层级和状态

| 字段 | 语义 |
| --- | --- |
| membership_source | cgroup 或 process_tree；命令匹配模式的归属为进程树推断 |
| process_keys / items[].service_keys | 服务到进程及进程到服务的引用；同一进程可以属于多个显式配置的服务，但 items 中只出现一次 |
| parent_key | 当前已采集进程集合内经过 start_ticks 验证的父进程身份；不一定属于同一个服务 |
| root_keys | 该服务成员集合中当前没有父成员的进程，用于构建森林；不等于业务副本数量 |
| process_count / reported_count | 当前识别的存活进程数 / 实际包含明细数，不含僵尸；截取或退出竞态时可以不同 |
| complete | 成员与明细是否完整；false 时 RSS/线程等完整服务合计缺失 |
| state | running 存在成员；stopped 未发现成员且采集成功；degraded 存在成员但采集不完整或命令根已退出而后代仍存活；unknown 无成员且无法确认采集成功 |
| lifecycle_source | procfs 或 pidfd+procfs；后者通过可用 pidfd 辅助发现退出，仍定期发现新进程并校验身份 |
| observed_starts/exits/restarts | 本次 Agent 生命周期内观察到的计数，不是历史完整事件日志，不保证捕获采样间隔中的短命进程 |

进程树与服务归属分离：cgroup 模式包含目标组及可选下级组；父进程退出不会让仍在组内的子进程丢失归属。命令模式默认记录匹配根及其后代，对已识别后代重新归属后保留关联；新后代受 process-discovery-interval 影响。Agent 初次启动时已经脱离原父进程的孤儿进程，无法仅靠命令根推断归属，此类服务宜使用 cgroup。

只在服务内按 parent_key 关联树，找不到父成员时作为根；允许多个根，并防御瞬时缺失或循环异常。界面应通过服务名显示业务含义，通过 PID/start_ticks 显示进程实例。不要把多个相互重叠服务的汇总再次相加。

observed_starts/exits 反映服务成员进入或离开，不保证代表系统层进程创建或死亡。首轮已存在进程不计 observed_starts。observed_restarts 依据已观察到停止后重新出现、命令匹配根集合整体替换或 cgroup 身份改变计算；子进程重新归属不单独算作重启。进程存在不等于业务健康；本功能不执行启动命令、不自动拉起服务。

### 服务指标与窗口

服务速率放在 `windows[].rates[service.key]`，字段为 cpu_time_ns、cpu_percent、read_bytes、write_bytes。CPU 以一个逻辑核为 100%，read/write 为 bytes/s。`windows[].service_status[service.key]` 针对 cpu_time_ns/read_bytes/write_bytes 标注：

- ok：可计算；
- insufficient_or_reset：对应源没有连续的可用累计计数，可能为首次采样或重置；
- membership_changed_or_incomplete：进程汇总窗口成员变化或明细不完整。

窗口不足时仍使用既有 windows.status=insufficient_samples，此时可能没有 service_status。缺失值不得转成 0。

默认 include_children=true 时，CPU 和 I/O 优先使用可用的 cgroup v2 cpu.stat/io.stat，或 v1 cpuacct.usage/可用递归 blkio 统计。通过挂载信息、接口存在性、权限选择来源，不单凭内核版本断言支持。混合挂载时不从另一版本层级借用统计；v1 不同控制器组的成员不一致时退回进程汇总。原生组累计计数允许成员变化且保留已退出进程的组内消耗；无对应接口时退回 procfs_sum，仅在整个窗口成员集合稳定、计数连续、明细完整时求和。include_children=false 使用直接成员的进程汇总，避免混入下级组的内核统计。

`metric_sources` 分别说明 cpu/io/memory/rss_sum 的来源。cgroup_memory_bytes 是内核组内存记账，v1 记账还受控制器层级设置影响；rss_sum_bytes 是进程 RSS 合计，可能重复计算共享页，不能当作无重复物理内存。两者不是相同指标。FD 是各进程 FD 数合计，同样不是去重的内核文件对象数。

可选 process-pss-enabled 开启后，优先从 smaps_rollup、缺失时从 smaps 获取 PSS，按 process-pss-interval（默认 30s）缓存。进程项包含 pss_bytes/pss_at，服务包含 pss_sum_bytes/pss_oldest_at，后者标记成员 PSS 中最旧的采集时间。PSS 不使用 1s 窗口冒充实时值。无法取得所有成员 PSS 时不生成服务 PSS 合计。

### Shell 脚本参考指标

保留 PID、threads、rss_bytes、窗口 cpu_percent、累计 io_counters.read_bytes/write_bytes、显式 jvm_max_heap_bytes/jvm_max_heap_option。额外提供 PPID、UID、状态、虚拟内存、内存占比、FD、启动时间、运行时长、缺页与上下文切换速率。脚本原先固定为 0 的网络列不输出。

进程 CPU 使用 AT_CLKTCK 换算，不假定 100 Hz；窗口 cpu_percent = cpu_time_ns / 10000000。IO 中 rchar/wchar 是系统调用层字符数，syscr/syscw 是调用次数，不同于存储 read_bytes/write_bytes。minor_faults/major_faults/voluntary_context_switches/involuntary_context_switches 的速率为 events/s。

-Xmx 提取完整参数，支持无单位字节或 K/M/G/T，大小写不敏感，重复时取最后一个可解析值；未显式指定就缺失，不猜测 JVM 默认值，不采集真实堆使用量。原始命令行不会上报。

process-limit 对所有目标服务的不同进程明细设置总上限，优先按 CPU 增量、RSS、PID 排序；超限不改变服务归属，只让服务明细不完整。cgroup 原生资源计数与明细截取独立，仍可有效。processes.matched/reported/truncated 是全局目标进程数量，matches 是按服务名称的成员数；各服务可能重叠。

没有配置服务、服务已停止、缺少权限或接口、被截取是不同状态。读取失败会以 issues/缺失字段反映，不使用零模拟。系统仍以 Linux >= 4.18 为基线；pidfd_open 根据运行时探测启用，否则退回 procfs。上游 Linux 5.3 引入该接口，发行版可能回移到较早内核。PSS 等接口同样依赖内核编译选项与权限。

## 7. 配置清单与文件系统

inventory_json 顶层字段：host_id、collected_at、system、hardware、block_devices、lvm、lvm_status、issues。

| 字段 | 内容与约定 |
| --- | --- |
| system | hostname、id/version_id/pretty_name、kernel_release、architecture、boot_id、booted_at；值为字符串 |
| hardware.cpu | 型号、可见逻辑 CPU / 核 / 插槽、在线列表等，按能力提供 |
| hardware.dmi / memory_devices / network_interfaces | 厂商机型序列号、DIMM、网卡和驱动等 |

`hardware.network_interfaces[].addresses` 为该网卡配置的 IPv4/IPv6 地址数组，保留 CIDR 子网前缀，例如 `["192.0.2.20/24", "2001:db8::20/64"]`。Linux 与 Windows Agent 均提供，包含回环和链路本地地址。空数组表示网卡没有配置地址；字段缺失表示旧版 Agent 或采集失败，应结合 `issues` 判断。地址随 inventory 的采集周期更新，不代表公网出口地址或当前连接的远端地址。Server 列表从该字段去重提取主机 IP，并省略回环、链路本地、组播和未指定地址；网卡详情保留全部地址。
| block_devices | 以 major:minor 为键，含 path/name/kind/size_bytes、parents、型号序列号、分区表、分区类型和内容签名等 |
| block_devices[].parents | 指向该块设备的底层设备，不是挂载点路径 |
| unpartitioned | 磁盘未划分空间，bytes 总量与 regions；regions 的 end_sector_inclusive 为包含末端扇区 |
| lvm | physical_volumes、volume_groups、logical_volumes、logical_volume_segments；来自 LVM 工具，数值通常为十进制字符串，容量为字节字符串，需允许小数 |
| lvm_status | ok / partial / unavailable；不能因缺失 lvm 就认定主机没有 LVM |

未划分空间（分区表）、VG 剩余空间（LVM）和挂载点可用容量（文件系统）属于不同层次，不能相互替代。block_devices 中 start_sector_512_bytes 使用 512 字节单位；unpartitioned.regions 使用其 sector_bytes 指定的扇区大小。

filesystems_json 包含 collected_at、mounts，异常时含 issue。每个挂载项有 mount_id、device（major:minor）、root、target、fstype、source、read_only，以及可选 capacity、capacity_at、capacity_issue。

capacity 的 total_bytes、used_bytes、available_bytes、total_inodes、free_inodes 来自 statfs。available_bytes 是非特权进程可用空间，因此未必等于 total_bytes-used_bytes。跳过的远程、虚拟或未知文件系统保留挂载项和 capacity_issue，容量字段缺失。

## 8. 使用本系统 Server HTTP API

Web/API 加密由 web-tls-enabled/web-cert/web-key 配置，独立于 gRPC。除 `/healthz` 外所有端点要求 HTTP Basic Auth。响应为 JSON；错误形式为 `{"error":"..."}`。

| 请求 | 返回 |
| --- | --- |
| GET /healthz | 进程 HTTP 健康状态，不能代替数据库/Agent 健康检查 |
| GET /api/hosts | 主机摘要数组，含 host_id/hostname/online/collection_status/booted_at/资源利用率 |
| GET /api/hosts/{host_id} | 主机详情，含 metrics/filesystems/inventory 最新保存对象及其接收/采集时间 |
| DELETE /api/hosts/{host_id} | 退役离线主机。携带 `Content-Type: application/json`，成功返回 204，活动连接返回 409。删除样本和配置版本，保留告警审计历史。Agent 后续重新连接时会重新注册。 |
| GET /api/hosts/{host_id}/history?range=1h | 最多 3000 个历史点，按接收时间升序；range 为大于 0 且不超过 168h 的 Go 时长。可选 since_ms 为包含边界的接收时间（Unix 毫秒），与 range 共同限制查询范围 |
| POST /api/hosts/{host_id}/query/latest | 通过现有流获取 Agent 最新缓存，返回 metrics/filesystems |
| POST /api/hosts/{host_id}/query/inventory | 获取 Agent 清单缓存，返回 inventory |

示例（本机 HTTP）：

```sh
curl --user monitor http://127.0.0.1:8080/api/hosts
curl --user monitor http://127.0.0.1:8080/api/hosts/linux-node
curl --user monitor 'http://127.0.0.1:8080/api/hosts/linux-node/history?range=1h'
curl --user monitor -X POST -H 'Content-Type: application/json' \
  http://127.0.0.1:8080/api/hosts/linux-node/query/latest
```

curl 将交互式询问密码。HTTPS 使用可信 CA（例如 curl --cacert），以实际部署地址替换示例 URL。POST 查询要求 Content-Type 精确为 application/json，不需要请求体。

详情包含 last_seen_ms、latest_received_ms、inventory_ms、report_interval_ms 等 Unix 毫秒时间。online 来自当前活动会话与心跳；重启 Server 后保存的旧主机应为离线，直到 Agent 重连。collection_status 为 active / stalled / warming_up / unknown，在线不代表指标正在推进。

历史点包含 collected_at、received_ms、window_ms、elapsed_ms、cpu_percent、memory_percent、swap_percent、rates、filesystems、inventory_version。rates 默认使用基础计算窗口。可用 `window_ms=30000` 请求 30 秒窗口，窗口缺失时对应 CPU 和速率字段为空。rates 包含进程和服务分组；额外返回 services 服务汇总与 service_status，可查询服务 RSS/CPU/I/O 趋势。历史接口不返回完整 processes.items，每次查询返回一个计算窗口，不能据此还原每个历史进程的 RSS 或 Xmx。完整原始快照保存在数据库中，API 扩展应另行约定，不建议第三方直接依赖内部表结构。切换数据库不会改变 HTTP API。

查询常见错误：401 未认证；404 未知主机详情；409 主机不在线；415 缺少指定 Content-Type；429 待查询队列满；502 Agent 返回错误或响应无效；504 查询超时。history 对未知主机可能返回空数组。接口不提供跨页历史导出。

## 9. 兼容性与集成检查

JSON 字段采用可加性演进，消费者应忽略未知字段，保留未知设备类型/分组，处理缺失与 null，不以字段顺序解析。整数计数可能超过 JavaScript 安全整数范围，若必须无损保存 uint64，应使用支持大整数的 JSON 解析器；本协议不会把 JSON uint64 自动转为字符串。

本系统按去掉 collected_at 后的清单内容计算配置版本。第三方可使用自己的版本算法，但不要将清单采集时间变化误当配置变化。不要将启动预热、采集权限失败或不支持接口转换为 0。

建议验收：两台主机分别注册；重复主机 ID 被拒绝；Token/证书错误被拒绝；1s 与 30s 窗口显示不同口径；心跳持续但样本序号不变能标记采集停滞；断网后离线且重连不补传；Agent 重启后同 sample_id 不与旧 run_id 冲突；PID 复用不产生跨进程速率；无业务进程、缺少 LVM 工具或无法读取 io 时正确显示缺失状态。

## 10. Python 最小接收示例

以下示例用于隔离测试中的明文接收，演示 Hello/Ack、心跳和 JSON 解码。它没有生产所需的持久化、重复会话管理或反向查询队列；部署 mTLS 时须按第 2 节验证客户端证书身份。

先安装 grpcio/grpcio-tools，并从工程根目录生成 Python 绑定：

```sh
mkdir -p generated
python -m grpc_tools.protoc -I protocol --python_out=generated \
  --grpc_python_out=generated protocol/monitor.proto
```

将以下代码保存为 generated/receiver.py，运行 `python generated/receiver.py`，并配置 Agent：`-server 127.0.0.1:8443 -tls-enabled=false`（远程 Agent 需改用可达的监听地址）。

```python
import asyncio
import json
import os
import re
import secrets

import grpc
import monitor_pb2 as pb
import monitor_pb2_grpc as rpc


class Receiver(rpc.MonitorServicer):
    async def Connect(self, messages, context):
        expected = os.environ.get("MONITOR_AUTH_TOKEN", "")
        values = [v for k, v in context.invocation_metadata() if k == "authorization"]
        if expected and (len(values) != 1 or not secrets.compare_digest(
                values[0], "Bearer " + expected)):
            await context.abort(grpc.StatusCode.UNAUTHENTICATED, "invalid token")
        hello = None
        async for message in messages:
            kind = message.WhichOneof("body")
            if hello is None:
                if kind != "hello":
                    await context.abort(grpc.StatusCode.INVALID_ARGUMENT, "Hello required")
                hello = message.hello
                if (not re.fullmatch(r"[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}", hello.host_id)
                        or not re.fullmatch(r"[0-9a-fA-F]{32}", hello.run_id)
                        or not 1000 <= hello.report_interval_ms <= 86400000):
                    await context.abort(grpc.StatusCode.INVALID_ARGUMENT, "invalid Hello")
                yield pb.ServerMessage(ack=pb.Ack())
            elif kind == "heartbeat":
                # Update liveness and latest_sample_id in your platform.
                yield pb.ServerMessage(ack=pb.Ack())
            elif kind == "snapshot":
                try:
                    payload = {
                        name: json.loads(raw)
                        for name in ("metrics_json", "filesystems_json", "inventory_json")
                        if (raw := getattr(message.snapshot, name))
                    }
                except (ValueError, UnicodeDecodeError):
                    await context.abort(grpc.StatusCode.INVALID_ARGUMENT, "invalid JSON")
                metrics = payload.get("metrics_json", {})
                # Validate/persist payload; deduplicate by host_id, run_id, sample_id.
                print(hello.host_id, hello.run_id, metrics.get("sample_id"))
            else:
                await context.abort(grpc.StatusCode.INVALID_ARGUMENT, "unexpected message")


async def main():
    server = grpc.aio.server(options=[
        ("grpc.max_receive_message_length", 32 << 20),
        ("grpc.max_send_message_length", 32 << 20),
    ])
    rpc.add_MonitorServicer_to_server(Receiver(), server)
    server.add_insecure_port("127.0.0.1:8443")
    await server.start()
    await server.wait_for_termination()


asyncio.run(main())
```

示例中的进程打印不是持久化确认。完整平台还需按前文实现连接超时、数据校验、在线/采集状态、队列容量和资源限制。


## Windows Agent 字段

Windows 与 Linux 共用快照协议。Windows 主机的 `inventory.system.id` 为 `windows`，`system_volume` 为系统卷挂载路径。挂载路径可为盘符根目录或本地卷的目录挂载点。`memory_available_source=GlobalMemoryStatusEx` 表示从物理内存总量和可用量计算使用量。

`processes.lifecycle_source=windows_process_snapshot` 表示进程数据来自 Win32 快照。进程身份中的 `start_ticks` 使用 Windows 创建时间 FILETIME，作为不透明身份的一部分。Windows 进程的 `working_set_bytes` 为工作集字节数，采集成功时也写入兼容字段 `rss_bytes`。`handle_count` 为 Windows 句柄数。服务的 `membership_source` 为 `windows_scm` 或 `windows_executable`。共享宿主进程的 SCM 服务保留自身状态，各服务资源用量留空。

SCM 只在明确返回停止时上报 `stopped`，启停过渡、查询权限不足和服务不存在使用 `unknown`。进程 CPU 仍以单核时间占比表示，整机 CPU 以全部可采集处理器组为分母。Windows 不上报 Linux 特有的 PSS、cgroup、LVM 或 PSI 字段。


## 磁盘 I/O 瓶颈指标

Linux 的 `windows[].rates["disk/<major>:<minor>/<name>"]` 增加以下派生指标，均以该窗口实际经过时间计算，计数器缺失或复位时不生成：

| 字段 | 含义 |
| --- | --- |
| `io_time_ms` | 设备忙碌时间增量，单位 ms/s |
| `weighted_io_time_ms` | 加权 I/O 时间增量，单位 ms/s |
| `util_percent` | 忙碌时间占窗口比例，0–100 |
| `avg_queue_depth` | 加权 I/O 时间增量 / 实际窗口毫秒数 |
| `read_await_ms` / `write_await_ms` | 读/写完成耗时增量除以相应完成次数，单位 ms；完成次数为零时字段缺失 |

这些指标来自 `/proc/diskstats`；util% 对并行设备不等于性能上限，不能仅凭此值判断饱和。Windows 使用下面的独立设备分组和原生计数器口径。


## Windows 整机 CPU 口径与来源

新增可选 `windows[].cpu_selection`，字段包含 `requested`（auto/time/utility）、`preferred`、`actual`、`source`、`reason`、`windows_build`，以及回退时的 `fallback`、计数器故障时的 `counter_issues`。

`windows[].cpu_percent.cpu` 保留 `busy` 作为 0–100 的主指标，并增加 `time_busy`（PDH 时间占用）、`utility`（PDH 性能利用率，原始值可超过 100）、`kernel_busy`（GetSystemTimes 时间占用对照值）。分项 user/system/idle 仍是时间口径，不应拿它们与 utility 主指标相加验证。Windows 不上报 Linux 专属 iowait。计数器不可用时对应比较值缺失，无数据不补零。

`busy` 的定义应结合每个窗口的 `cpu_selection.actual` 理解，不能在切换口径前后直接做连续趋势或跨口径聚合。旧版 Windows Agent 没有 cpu_selection，使用 GetSystemTimes 的时间口径。进程和服务的 cpu_percent 仍按单核 100% 计算，与整机指标分开解释。

Server 历史 API 增加 `cpu_selection`、`cpu_time_percent`、`cpu_utility_percent`，列表摘要增加 `cpu_selection`。自动策略和手动覆盖方式见安装说明。


## Windows 磁盘性能字段

`windows[].rates["disk/windows/physical/<PDH实例名>"]` 表示物理磁盘性能实例，`disk/windows/logical/<PDH实例名>` 表示逻辑卷性能实例。例如物理实例 `0 C:`、逻辑实例 `C:`。保留 PDH 实例名作为不透明标识；实例名变化后视作新分组。`_Total` 聚合实例不上传，物理磁盘和逻辑卷不得重复累加。

| 字段 | PDH 英文计数器 | 输出单位 |
| --- | --- | --- |
| `read_bytes` / `write_bytes` | Disk Read Bytes/sec / Disk Write Bytes/sec | byte/s |
| `reads` / `writes` | Disk Reads/sec / Disk Writes/sec | 次/s |
| `read_await_ms` / `write_await_ms` | Avg. Disk sec/Read / Avg. Disk sec/Write | ms，原生秒值乘 1000 |
| `avg_queue_depth` | Avg. Disk Queue Length | 平均排队/进行中的请求数 |
| `util_percent` | 100 − % Idle Time | 0–100% |

基于 `PdhGetRawCounterArrayW` 获取各实例原始值，通过 `PdhCalculateCounterFromRawValue` 按相应计数器类型计算窗口值。长窗口使用原始端点，不是短窗口延迟或百分比的算术平均；PDH 时间基准参与原生计算。`rate_elapsed_ms` 使用原始读数 FILETIME 时间戳跨度，仅作为实际窗口信息，不能用它重新解释所有 PDH 计数器公式。无完成 I/O 时不输出延迟，不报告 Linux 特有的 `io_time_ms`、`weighted_io_time_ms`。权限或计数器故障经 `issues`、`rate_issues` 报告，首帧或中间缺样不伪造零值。Server 历史 API 复用相同分组和字段，不需要协议或数据库迁移。


## Windows 提交内存、页面文件、GPU 与硬件清单

以下是可选扩展字段，旧 Agent 可缺失；原有协议及数据库表不变。

| 位置 | 字段 | 单位 / 语义 |
| --- | --- | --- |
| `memory_bytes` | `commit_used`, `commit_limit`, `commit_available`, `commit_peak` | 系统提交内存，byte，当前状态及启动以来峰值 |
| `memory_bytes` | `pagefile_total`, `pagefile_used`, `pagefile_peak_sum` | 页面文件当前总量/占用、各文件峰值之和，byte |
| `page_files[]` | `name`, `total_bytes`, `used_bytes`, `peak_bytes` | 每个页面文件的当前状态，不是计算窗口平均值 |
| `windows[].rates.vm` | `pages_input`, `pages_output` | 页/s，实际计算窗口；输入包含文件后备页 |
| `windows[].rates.vm` | `page_reads`, `page_writes` | 换页相关 I/O 次/s，不是页数 |
| `gpu_info[group]` | `source`, `adapter_key` 或 `uuid`, `window`, 可选 `name`, `pci_bus_id` | 来源、关联标识和采样窗口说明 |
| `gauges[group]` | `dedicated_used_bytes`, `shared_used_bytes` | GPU 当前显存使用量，byte |
| `windows[].rates[group]` | `engine_<编号>_<类型>`, `busy_percent` | GPU 引擎百分比及最忙引擎百分比，0–100 |
| `windows[].rates[process.key]` | `gpu_percent`, `gpu_<适配器/节点>_engine_*` | 已监控进程的最忙 GPU 引擎及引擎细项 |
| `gauges[process.key]` | `gpu_dedicated_used_bytes`, `gpu_shared_used_bytes` | 已监控进程跨适配器 GPU 内存合计，驱动统计口径 |

Windows PDH GPU 分组为 `gpu/windows/<LUID高32位-低32位>/phys_<节点>`。LUID 用两个 8 位小写十六进制数表示；清单 `hardware.gpus[].key` 不含物理节点后缀。同一物理引擎跨进程求和后再取各引擎最大值作为主指标，不跨卡/引擎直接求和。没有有效基线、实例退出或数据不完整时省略主指标，并在 `rate_issues` 报告；未取得 GPU 实例不代表空闲。

可选 NVML 分组为 `gpu/nvidia/<UUID>`，`gpu_info[group].source=nvidia_nvml`、`window=driver_defined`。`gauges[group]` 可包含 `gpu_percent`、`memory_controller_percent`、`dedicated_total_bytes`、`dedicated_used_bytes`、`dedicated_free_bytes`、`temperature_celsius`、`power_milliwatts`、`graphics_clock_mhz`、`memory_clock_mhz`、`fan_percent`、`pcie_tx_kb_per_second`、`pcie_rx_kb_per_second`、`pcie_link_generation`、`pcie_link_width`、`ecc_corrected_total`、`ecc_uncorrected_total`。保留原生单位与内部采样窗口；ECC 是设备累计计数，不能直接作为速率。各单项可能不支持，缺失不等于零，不能将 NVML 利用率与 PDH 长窗口平均混为同一口径。

硬件清单复用 `hardware.dmi`、`hardware.cpu`、`hardware.memory_devices`，新增 `memory_arrays`、`memory_slots_total`、`system_slots`、`gpus`、`pci_devices`；`system.firmware_mode` 为 BIOS/UEFI。内存条的 `size_bytes` 是容量，`configured_speed_mts` 为固件报告的配置速率，`populated=false` 表示明确的空槽，未知信息省略。PCI/PCIe 设备可包含实例 ID、设备描述、位置路径、当前/最大链路速率编码与宽度、驱动版本；速率编码 1～6 对应 2.5/5/8/16/32/64 GT/s。GPU 的 `pci_candidates` 为候选关系，不能当成已确认的一一映射。专用显存容量使用 SIZE_T，不依赖可能截断大显存的 Win32_VideoController.AdapterRAM。

历史 API 增加 `commit_percent`、`pagefile_percent`、`memory_bytes`、`page_files`、`gpu_info`、`gauges`。页面文件容量为零时百分比缺失；Windows 不写入 Linux `swap_*`。历史 `gauges` 只保留 GPU 分组和请求的选定进程分组；设备引擎速率仍随 `window_ms` 选择，当前状态值与 NVML 内部采样值不因此重新平均。

## Agent 版本、能力与上报周期峰值

新增字段在 Snapshot.metrics_json 内，沿用现有 gRPC 协议。接收方应容忍旧版缺失字段及将来新增的能力键。Web 主机列表中的 agent 来自最新落库快照。

- agent.version、git_commit、built_at、platform 记录版本、源码提交、UTC 编译时间及目标平台。GitHub 构建注入标签或开发版本。手动构建未注入时版本为 dev，无法确定的字段为 unknown。
- capabilities 以采集项为键。state 可为 ok、permission_denied、unsupported_os、not_configured、warming_up、failed、unavailable。reason 可选。状态依据基础窗口判断，其他计算窗口独立查看 windows[].status。没有能力清单的旧版本标为未上报，不能据此判定权限不足。
- peaks 按资源键、指标键两级组织，每项含 max、at、count，分别是峰值、Agent 采集时间及有效观测数。system 下含 cpu_percent 和 memory_percent，其他组按 rates 的键和单位记录。取基础窗口有效样本，计数器预热与异常间隔不作为速率样本。0 是有效值。可用资源最多跟踪 2048 组，断线重连不补历史，人工查询不消耗统计。峰值随推送发送，不改变 windows 中的即时值。
- 例子 `metrics.peaks.system.cpu_percent.max` 为本次推送周期观测到的 CPU 峰值。1 秒采样、30 秒推送时为有效 1 秒窗口中的最大值。短于采样间隔的尖峰仍可能被平滑。

## 网络连续分段均值

默认 1 秒基础采样配合 `windows=5s,30s`。Agent 在每次采样后更新滚动结果，推送时 `windows[].rates[网卡键]` 提供以该次采样为终点的速率。CPU、磁盘、服务和进程沿用各自窗口内的消耗量或累计计数差，容量类瞬时读数保持原语义。

另在 `metrics.network_averages[网卡键]` 传递上次推送后已完成的各档连续区间。同一档的相邻区间共用端点，不重叠。各档独立计时。稳定采样时 30 秒内包含 6 个 5 秒段和 1 个 30 秒段，调度、启动预热和推送边界会影响单次携带的段数。

```json
{"network_averages":{"net/eth0":[{"window_ms":5000,"end_ms":1800000000000,"elapsed_ms":5001.25,"rx_bytes":2000,"tx_bytes":0}]}}
```

- `window_ms` 为目标时长，`end_ms` 为 Agent 区间结束 Unix 毫秒，`elapsed_ms` 为网卡计数器两次读取的实际间隔。两个收发字段的单位均为 B/s，按累计字节差除以实际秒数计算。
- 仅网卡分段随推送批量发送。手动查询不消耗待发区间。断线重连丢弃未发记录，失败不补发。采样中断会重建基线。计数器缺失、重置或网卡身份变化时省略无效方向，零值表示确实没有流量。
- 每份上报最多 32768 条分段记录，按所有网卡和窗口合计。超过时标记 `network_averages_truncated=true`。可缩短推送周期减少每批记录数。
- 历史接口 `view=dashboard&network=net%2Feth0` 按网卡返回，基础窗口带全部附加档，指定附加窗口只带匹配档。分段随明细保留。长期汇总中的收发速率沿用各滚动窗口在推送时的值。
