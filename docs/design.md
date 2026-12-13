# ModelCutover 设计说明

本文说明 ModelCutover 为什么做、控制面如何建模、设计取舍与边界，以及源码阅读入口。日常使用和配置字段见 [README.md](../README.md)，本地集群验证记录见 [verification.md](verification.md)。

## 1. 通用部署方案为什么不够

面向单卡到几张 GPU 上的推理服务（OpenAI 兼容接口），日常操作是换权重、换量化版本、调启动参数。要解决的不是「怎么把 Pod 跑起来」，而是版本切换这一次操作本身。

### 1.1 Surge 的显存死锁

显存不能超卖，也不能压缩。一张卡上跑着旧版权重时，第二份往往申请不到设备或显存不够。Deployment 在 `maxUnavailable=0` 时要求新 Pod 就绪才替换旧 Pod，而新 Pod 停在 `Pending`、旧 Pod 继续占卡，两边互相等待。`ProgressDeadlineExceeded` 只报状态，不会自动回滚。

ModelCutover 的做法是每个 release 一个独立 Deployment，副本数由控制器直接控制。`Surge` 保留完整旧版，候选在发布期限内起不来就转入一次有界恢复；资源确实只够一套时，用户显式选 `ScaleInFirst` 先停旧再起新。

### 1.2 生成结果不可混跑

CPU 微服务新旧版本混跑的前提是接口兼容、响应等价。生成式模型换了权重或量化版本后，同一段 prompt 的语气、格式约束和知识边界都可能变化，而且两边都返回 200。多轮会话落在两个版本上会突然变味，客户端网关拿不到错误码。副本数较少时，为版本切换再引入数据面代理也不划算。

ModelCutover 只做一次性切流（改稳定 Service 的 `selector`），不做按比例灰度，也不保留长期混跑。

### 1.3 进程活着不等于能出 token

模型加载慢，启动路径多，TCP 端口监听和 HTTP 200 都不能证明推理可用。ModelCutover 在切流前由控制器直连候选 Pod IP 发一次短输入生成请求（`stream: false`、`max_tokens: 16`），要求正确模型返回非空内容（`text`、`message.content` 或 `reasoning_content`）或 `usage.completion_tokens > 0` 才算通过。

### 1.4 恢复代价取决于资源

重新调度 Pod、加载权重并跑通生成远慢于改 selector，所以恢复要分情况看，不承诺固定回滚秒数：

- `Surge` 且尚未提交：旧版仍在运行，切回入口并确认端点即可；
- `ScaleInFirst`：旧版已经归零，按冻结基线快照重建、验收、切回，中间有停机窗口；
- 首次部署失败（无基线）：不虚构回滚，停候选、撤路由并记 `Failed`；
- 恢复本身受阻或到期：记失败、保留现场，不发起第二次恢复。

## 2. 控制面与数据面

控制器不在请求链路上。控制器停止时，已有路由、Deployment 和原生探针继续工作，新的发布和恢复暂停。

```mermaid
flowchart LR
    subgraph DataPlane["数据面（控制器不在链路上）"]
        Client["客户端 / Ingress / Gateway"] --> Svc["稳定 Service<br/>ClusterIP + 命名端口 http<br/>selector: release=X"]
        Svc --> OldDep["Release A Deployment<br/>(稳定版)"]
        Svc -. "切流后指向" .-> NewDep["Release B Deployment<br/>(候选版)"]
    end

    subgraph ControlPlane["控制面（Observe → Decide → Apply）"]
        Obs["1. Observe<br/>读 CR / Deploy / Pod / Svc / EndpointSlice<br/>直连候选 PodIP 验收"]
        Dec["2. Decide（纯函数 + 注入时钟）<br/>按 Snapshot 与三组持久化记录<br/>产出至多 1 个动作 + 目标 status"]
        App["3. Apply<br/>执行幂等资源动作<br/>将切流时刻补回 status"]
        Store["StatusStore<br/>唯一写入口（APIReader + 乐观锁 MergePatch）"]

        Obs --> Dec --> App --> Store
    end

    Obs -. "直连 PodIP 验收" .-> NewDep
    App -. "创建/扩缩/删除" .-> OldDep
    App -. "创建/扩缩/删除" .-> NewDep
    App -. "SwitchService / DetachService" .-> Svc
```

## 3. 五个核心模型

### 3.1 四类标识（`internal/identity`）

| 标识 | 原像 | 长度 | 回答的问题 | 用途 |
| --- | --- | --- | --- | --- |
| `revision` 短哈希 | 权重 digest 去掉 `sha256:` 前缀 | 12 | 这个 Pod 跑的是哪份权重？ | 只写标签用于展示，不判相等 |
| `template-hash` | 有效模板规范化 JSON 的 SHA-256 | 64 | 这个 Deployment 被外部改过没有？ | 写注解防内容漂移，参与 `release` |
| `release` | `sha256(digest + "\n" + template-hash)` | 12 | 这是哪个部署单元、Service 该指谁？ | Deployment 名后缀、Service `selector` |
| `fingerprint` | revision + template-hash + runtime + GPU 模式/资源名 | 64 | 这次提交跟上次比内容变了没有？ | 判要不要发布、要不要阻断重试 |

- `revision`、`template`、`runtime`、`gpu` 任一变化都会产生新 `release` 与新 `fingerprint`；
- `replicas`、`updateStrategy`、`timeBudget`、`retryToken` 不进指纹，只改它们不会新建 `release`；
- 规范化顺序固定为先 `stripManagedMetadata` 再 `injectRunMetadata`，保证重复计算结果一致，且 runtime 和 GPU 配置参与模板哈希。

### 3.2 三组持久化记录（`api/v1alpha1/records.go`）

控制器随时可能被重启，`status` 只存现场推导不出来的事实：

- `status.stable`：最近提交的完整快照（目标身份、有效模板、runtime 快照、GPU 模式与已确认规模）；
- `status.operation`：本次操作冻结的目标、基线深拷贝（恢复只认它，不回头读 `spec`）、规模、策略、三段期限、切流时刻、恢复记录与结果；
- `status.lastAttempt`：最近一次受理的内容指纹、已消费的 `retryToken`、结果、原因与有界残留摘要。

「创建中、预热中、缩容中」这类执行阶段不写进 `status`，每轮直接从 Deployment、Pod 和 Service 现场推导。

### 3.3 一轮三步与每轮一个动作（`internal/controller`）

Kubernetes 跨对象没有事务，一轮做两件有因果依赖的事中途失败会停在中间态。控制器按三条规则工作：

1. `Observe → Decide → Apply` 分离：`Decide` 是纯函数，不读集群、不发 HTTP、不读系统时间（时间从 `internal/clock` 注入），可以完全离线跑表驱动单测；
2. 每轮最多一个资源动作，且首个资源副作用前必须先落盘状态：`ActionAcceptOperation` 与 `ActionBeginRecovery` 都只写 `status`；
3. `status` 只有 `StatusStore.Apply` 一个写入口：用 `client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})` 发送差异字段并携带 `resourceVersion` 乐观锁，遇到 409 经直读 apiserver 的 `APIReader` 重读并以 10ms→100ms 退避重试（最多 5 次）；同时固定 `MaxConcurrentReconciles=1` 串行化本实例调谐。

### 3.4 决策顺序与 12 动作闭集（`internal/controller/decide.go`）

`Decide` 按以下顺序判断，顺序不能换：

1. `snapshot.Problems` 非空 → `decideBlocked`（归属漂移、内容漂移、端口或接流契约不成立时阻断危险动作）；
2. `operation.Result` 非空 → `decideCleanup`（旧版归零 → 等 Pod 退出 → 删除 Deployment → 释放 operation；零副本无 Pod 仅删对象失败时走收尾豁免，把残留摘要写进 `lastAttempt.residue`）；
3. `operation.Recovering()` → `decideRecovery`（按冻结 `Baseline` 恢复，恢复预算独立且锁定后不撤销）；
4. `operation.InFlight()` → `decideRollout`（发布期限 → `ScaleInFirst` 停旧 → 创建候选 → 原生就绪 → 验收 → 切流 → 传播等待 → 端点确认 → 提交）；
5. 其余 → `decideIdle`（清理残留 → 失败重试阻断 → 同版规模对齐 → 受理新操作）。

具名动作共 12 个（另有 `ActionNone`）：

- 只写 `status`（7 个）：`AcceptOperation`、`CommitStable`、`BeginRecovery`、`FinishRecovery`、`RecordFailure`、`FinishOperation`、`UpdateStableReplicas`；
- 写集群资源（5 个，`RequiresResource() == true`）：`CreateDeployment`、`ScaleDeployment`、`DeleteDeployment`、`SwitchService`、`DetachService`。

### 3.5 `phase` 只做展示（`internal/controller/presentation.go`）

四个 `phase`（`Updating` / `Recovering` / `Ready` / `Blocked`）和四条 `condition`（`Available` / `RolloutSucceeded` / `RecoveryBlocked` / `CleanupBlocked`）都由决策结果投影出来，不参与下一轮业务分支判断。

## 4. 设计取舍

| 设计点 | 做法 | 原因与代价 |
| --- | --- | --- |
| 稳定入口撤路由 | selector 置为保留值 `reserved-no-release` | 空 selector 在 K8s 里会选中 namespace 下全部 Pod，语义相反 |
| CRD 模板字段 | 用 `runtime.RawExtension` 而不是 `corev1.PodTemplateSpec` | CRD 体积控制在 ~26KB（展开完整 PodTemplateSpec 会接近 2MB）；模板约束改由准入 webhook 与运行时自检兜底 |
| 归属核对与直读 | `internal/ownerref.ControlledBy` 只认 controller `ownerReference` UID；读 `ReplicaSet` 和 `Secret` 走 `APIReader` | 标签不可信；走缓存 Client 会隐式建全集群 informer，触发最小 RBAC 403 和额外内存占用 |
| 删除回收 | 不加删除 `finalizer`，Deployment 和 Service 挂 CR `ownerReference` | 避免控制器异常时卡住 CR 删除；代价是删除前不保证设备已释放 |
| 切流完成判据 | 传播等待到期 + `ServiceRelease == target` + `ForeignEndpoints == 0` + `TargetEndpoints == replicas` | 避免 kube-proxy 规则还没同步完或旧端点仍在接流时提前提交 |
| 验收边界 | 切流前直连 Pod IP 发生成请求，结果按 `release + containerID + restartCount` 缓存在内存 | 控制器重启后重新验收，不建持久化进度库；切流后 ReplicaSet 补建的 Pod 只凭原生 `readinessProbe` 接流 |

## 5. 与通用方案的对比

| 维度 | Deployment 滚动更新 | 通用渐进式交付工具 | ModelCutover |
| --- | --- | --- | --- |
| 流量切换语义 | 新旧 Pod 混跑，按批次替换 | 按比例或步骤灰度 | 一次性改 selector 指向目标 release，不混跑 |
| 版本身份 | Pod 模板哈希 | Revision 或镜像 tag | 四类标识分开（digest / template-hash / release / fingerprint） |
| 业务就绪判据 | kubelet 探针 | 探针 + 外部指标 | 切流前直连候选 Pod 做真实生成验收 |
| 失败判据 | 进展超时只报状态，不回滚 | 依赖外部指标窗口 | 发布期限到期或验收失败 |
| 失败之后 | 重建旧 ReplicaSet | 缩掉新版本切回 | 一次有界恢复、预算独立；失败内容不自动重发 |
| 数据面要求 | 无 | 常需要网关或网格 | 无，控制器不在请求链路上 |

## 6. 不做什么与不保证什么

不做：容量规划与调度仿真、切流后外部指标观察与自动回滚、按比例灰度、跨节点分布式推理、自动扩缩容、自研 GPU 虚拟化、版本历史库。

不保证：切流后 ReplicaSet 补出的 Pod 逐个再验收；Service 更新后所有节点和长连接同时切换；删除 CR 前设备已释放；`Shared` 模式下的显存或故障隔离；控制面端点恢复等价于客户端恢复。

## 7. 源码导览

| 路径 | 职责 |
| --- | --- |
| `api/v1alpha1/` | CRD Schema（`modelcutover_types.go`）、三组记录（`records.go`）、运行配置（`runtime.go`）、闭集常量（`common.go`）、`RawExtension` 辅助（`template.go`） |
| `internal/controller/` | `reconciler.go`（主流程）、`observe.go`（现场观察与验收）、`decide.go`（纯决策与 12 动作闭集）、`presentation.go`（展示投影）、`apply.go`（资源动作执行）、`status_store.go`（乐观锁 status 写入口）、`watches.go`（事件映射与过滤）、`metrics.go`（4 条 Prometheus 旁路指标） |
| `internal/identity/` | 模板规范化（`canonical.go`）与四类标识计算 |
| `internal/workload/` | 每个 release 一个 Deployment 的构建、归属/内容核对、副本调整与 Pod→RS→Deployment 归属链检查 |
| `internal/traffic/` | 稳定 Service 管理、selector 切换、`EndpointSlice` 端点计数与传播等待 |
| `internal/accept/` 与 `internal/protocol/` | OpenAI 兼容协议封装与直连 PodIP 真实生成验收（含协议字面量边界测试） |
| `internal/auth/` | 版本化 immutable Secret 的 Bearer token 直读 |
| `internal/ownerref/` 与 `internal/clock/` | controller UID 归属判定与测试时钟注入 |
| `internal/webhook/v1alpha1/` | Validating Admission Webhook（`failurePolicy=Fail`，仅拦主资源 create/update） |
