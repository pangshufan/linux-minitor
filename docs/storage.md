# 指标存储与升级

## 上线顺序

先备份数据库和现用 Server 程序，确认有空间容纳新增明细、索引和聚合。旧 Agent 可继续工作。先升级 Server，再分批升级 Agent。只有新版 Agent 能提供能力清单和周期内峰值。

建议在维护窗口停止旧 Server，使用与服务相同的工作目录、配置和数据库环境变量执行一次迁移。相对路径依工作目录解析。迁移命令不会监听端口，也不需要 Web 密码或 TLS 文件。

```sh
./bin/monitor-server -config configs/server-postgres.json -migrate-history
```

SQLite 将配置文件换为 server-sqlite.json。Windows 使用 bin\monitor-server.exe。迁移创建缺失表，每批最多提交 64 个样本。中断可重跑，已提交窗口不重复写入。迁移完成会为已结束的小时生成汇总，原始 samples 不改写或删除。正常服务启动后按 retention 清理过期数据，升级前请确认保留期覆盖希望保留的历史。迁移命令本身不执行清理。

```sql
SELECT count(*) FROM samples;
SELECT count(*) FROM metrics_system WHERE is_base=1;
SELECT host_id, max(received_ms), count(*) FROM metrics_system WHERE is_base=1 GROUP BY host_id;
SELECT step_ms, count(*) FROM metric_rollups GROUP BY step_ms;
```

停写时前两个结果应相等。未迁移的历史页仍能从原始快照读取。回退可停止新服务并换回原程序。原程序不维护新增表，再升级时应重新核对留存、执行迁移。若需完整恢复升级前的数据库状态，请恢复备份。

## 存储与保留

- samples 保留原始快照，沿用 host_id、run_id、sample_id 去重。hosts 保留最新快照。metrics_system 按样本和计算窗口保存主机数值列，metrics_resource 按资源标识保存磁盘、网卡、服务、进程、挂载点和 GPU 的数值列及扩展字段。新写入同一事务提交。结构化表中至少 1 KiB 的扩展字段在 gzip 后更小时自动压缩。原始快照仍会占用空间。
- 时间轴按 Server 接收时间分桶。每小时处理已结束且有新增样本的小时，分别计算 1 分钟、5 分钟、1 小时粒度的有效值数量、最小值、最大值、算术平均、最近秩 P95 和最大值时间。单项缺失不填零。按采集窗口独立分组。处理失败时暂缓本轮清理。短于一个小时的明细保留期可能导致聚合不完整，建议至少保留两小时。
- 系统汇总包含 cpu_percent、memory_percent、swap_percent、commit_percent、pagefile_percent、iowait_percent、cpu_peak、memory_peak。资源汇总使用资源键加冒号和字段名，如 net/eth0:rx_bytes。按实际键查询。保留 CPU、读写速率、收发速率、利用率、RSS 和容量等数值列。为控制基数，进程级历史只保留明细。
- 原始样本和结构化明细共用 retention，默认 168h。汇总 retention-1m、retention-5m、retention-1h 分别默认 2160h、8760h、26280h。配置为 Go duration 格式。退役主机时一并清理明细、汇总和待处理记录。
- cpu_peak 表示上报周期内的基础采集窗口峰值，max_at_ms 取 Agent 观测时间。其他汇总的 max_at_ms 使用 Server 接收时间。cpu_percent 表示各次上报时所选窗口的值。未上报的旧版峰值无法从历史推算。

## 可选 TimescaleDB

仅在明确设置 db-driver 为 postgres 且 timescaledb 为 true 时启用。请先由 DBA 在目标库安装并启用扩展。Server 不自动安装扩展，启用失败会显式报错。数据库账号需具有管理两张指标表、创建函数和设置策略的权限。先在副本验证兼容性，尤其是已有数据的表转换可能持锁。优先在首次迁移前启用。

```sql
SELECT extversion FROM pg_extension WHERE extname='timescaledb';
```

Server 使用 received_ms 整数时间、一天分块，配置 monitor_now_ms() 和按 host_id 分段的压缩策略。compress-after 默认 48h，设置为 0 跳过策略创建。已有策略由 DBA 维护，关闭开关不会删除既有策略或逆转超表。明细和汇总保留仍由 Server 统一执行。参考 [超表接口](https://docs.timescale.com/api/latest/hypertable/create_hypertable_old/)、[整数时间函数](https://docs.timescale.com/api/latest/hypertable/set_integer_now_func/) 和 [压缩策略](https://docs.timescale.com/api/latest/compression/add_compression_policy/)。

## 查询接口

沿用 Web 认证。资源键按 URL 参数编码。历史接口默认保留兼容输出。view=system 只读取主机指标，view=dashboard 额外读取所选资源、换页、挂载和 GPU。可组合 disk、network、service、process_key。每次按主机样本分页，同一时间的不同样本独立保留。

```text
GET /api/hosts/{id}/history?view=system&range=1h&window_ms=1000
GET /api/hosts/{id}/history?view=dashboard&range=6h&network=net%2Feth0&service=service%2Fapp
GET /api/hosts/{id}/rollups?range=168h&step=5m&window_ms=1000&metric=cpu_peak
```

汇总接口要求指定指标、计算窗口、时间跨度和粒度。每次最多 10000 桶，返回 received_ms、count、min、max、avg、p95、max_at_ms。实时页面仍使用明细，长周期查询使用 rollups。
