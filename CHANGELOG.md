# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Fixed
- 🐛 修复调度器并发崩溃：`StateManager` 此前返回共享 `*State` 指针，调度循环在不持锁的情况下遍历 GPU/任务 map，与 gRPC/REST 写操作并发会触发 Go `concurrent map iteration and map write` panic。现所有状态访问统一经由 `StateManager.Update`/`Read` 加锁串行化（已加 `-race` 并发测试验证）。
- 🐛 修复任务重复执行：心跳响应此前每个周期重发全部运行中任务，Agent 会反复为同一任务启动新进程。新增任务 `Dispatched` 标记使调度器对每个任务只下发一次，Agent 侧另有任务 ID 去重兜底。
- 🐛 修复任务队列无限增长：已调度任务此前永远滞留在优先级队列中并被每轮重复扫描。现任务被调度或取消后立即出队。
- 🐛 修复 Agent 离线无法检测：`agent.heartbeat_timeout` 配置项此前从未被使用。现定期检查心跳，超时 Agent 标记为离线，其 GPU 释放、运行中任务置为失败。
- 🐛 修复心跳覆盖 GPU 分配状态：Agent 心跳此前会把调度器标记为 busy 的 GPU 重置为 idle，导致同一 GPU 被重复分配。现 idle/busy/offline 完全由调度器掌管，心跳只更新利用率/显存遥测。
- 🐛 修复启动配额为零：`SetQuota` 在 Agent 注册前（GPU 总数为 0）调用会得到零配额且不再重算。现配额随 GPU 总数变化自动重算。
- 🐛 修复配置校验浮点 bug：`online_percent + batch_percent != 1.0` 的精确浮点比较误拒默认配置（`0.7+0.3 != 1.0`），改为容差比较。
- 🐛 修复快照恢复指针错乱：JSON 反序列化后任务队列与任务表是不同对象，现恢复时重新指向同一规范对象。
- 🐛 修复任务启动失败被重复上报。

### Added
- ✨ 高可用：主备状态复制（`ReplicationService.SyncState` 全量快照流式同步）、备节点 Ping 探活与自动提升为主、Agent 指数退避重连与主备故障切换。
- ✨ Docker 任务执行：真正的 `docker run`（`--gpus` 指定设备、容器内 `CUDA_VISIBLE_DEVICES`、环境变量注入）。
- ✨ 真实 GPU 遥测：心跳上报实际 GPU 利用率与显存占用。
- ✨ 任务取消：`DELETE /api/v1/tasks/{id}` 真正将待调度任务移出队列。
- ✨ Prometheus 指标：`GET /metrics` 以 Prometheus 文本曝光格式暴露 GPU/任务/队列/Agent/配额等指标（未引入新依赖）。
- ✨ GPU 亲和性调度：多 GPU 任务优先整体分配到单个节点（best-fit，优先填满较小节点以减少碎片），单节点放不下时才跨节点，且尽量少跨。
- ✅ 大幅扩充测试：调度器并发竞态测试、REST/gRPC API 测试、HA 复制与故障切换测试、Agent↔Scheduler 端到端集成测试、config、logger 单元测试。

### Changed
- 🔒 REST API 增加读/写/空闲超时，关闭改为优雅关闭（graceful shutdown）。
- 🔒 写类 REST 接口在非活跃 master 上返回 `503 Service Unavailable`。
- 🧹 停止跟踪误提交的运行时产物（状态快照、任务日志）。

### 规划中
- Web UI 管理界面
- 任务优先级动态调整
- 跨调度器重连的任务存活（进程重连），以及共享存储脑裂防护

## [0.1.0] - 2024-12-21

### Added
- 🎉 项目初始版本
- ⚙️ 核心调度器实现
  - FIFO + 优先级队列调度算法
  - 配额感知的资源管理
  - 事件驱动 + 定期扫描调度
- 🖥️ GPU Agent 功能
  - NVML 和 nvidia-smi GPU 检测
  - Docker 和 process 任务执行
  - 自动心跳和重连机制
- 🌐 双重 API 支持
  - HTTP REST API（用户接口）
  - gRPC API（Agent 内部通信）
- 📊 完整的状态管理
  - 内存状态存储
  - 定期快照持久化（30秒周期）
  - 故障恢复机制
- 📈 性能优化
  - 微秒级调度延迟（4-17μs）
  - O(n) 算法复杂度
  - 高并发支持
- 🧪 测试框架
  - 单元测试覆盖核心逻辑
  - 集成测试支持
  - 本地开发测试环境
- 📖 完整文档
  - 中英双语 README
  - 详细的设计文档
  - 开发指南和 API 文档
- 🐳 容器化支持
  - 多阶段 Docker 构建
  - Docker Compose 配置
  - Kubernetes 部署清单
- ⚡ CI/CD 流水线
  - GitHub Actions 自动化
  - 代码质量检查
  - 安全扫描
  - 多平台构建发布

### Technical Specifications
- **调度性能**: 4-17微秒调度延迟
- **集群规模**: 支持 50-200 GPU 节点
- **并发能力**: 设计吞吐量 1000 任务/秒
- **容错性**: Agent 自动重连，调度器快照恢复
- **配额管理**: 可配置在线/离线资源分配比例

### API Endpoints
- `POST /api/v1/tasks` - 提交任务
- `GET /api/v1/tasks/{id}` - 查询任务状态
- `DELETE /api/v1/tasks/{id}` - 取消任务
- `GET /api/v1/tasks` - 列出任务（支持过滤）
- `GET /api/v1/gpus` - 查询 GPU 资源
- `GET /api/v1/quota` - 查询配额状态
- `PUT /api/v1/quota` - 更新配额比例

### Configuration
- 调度器配置：端口、角色、配额、复制设置
- Agent 配置：GPU 检测、任务执行、心跳设置
- 本地测试配置：模拟 GPU 环境

[Unreleased]: https://github.com/chicogong/dgpu-scheduler/compare/v0.1.0...HEAD
[0.1.0]: https://github.com/chicogong/dgpu-scheduler/releases/tag/v0.1.0