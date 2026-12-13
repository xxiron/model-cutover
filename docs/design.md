# ModelCutover 设计与架构说明

本文说明 ModelCutover 为什么存在、控制面如何建模、与通用发布方案的边界差异，以及源码阅读入口。日常使用与配置字段见 [README.md](../README.md)，本地集群验证记录见 [verification.md](verification.md)。

---

## 1. 为什么通用部署方案在 GPU 推理上不够用

面向单卡到几张 GPU 的推理服务（OpenAI 兼容接口，日常操作为换权重、换量化版本、调启动参数），痛点不在「把 Pod 跑起来」，而在「版本切换这一次操作本身」：

### 1.1 Surge 的显存死锁
显存不可超卖也不可压缩。单卡跑着旧版权重时，第二份权重往往申请不到卡或显存不足。原生 `Deployment` 在 `maxUnavailable=0` 下要求新 Pod 就绪才替换旧 Pod，而新 Pod 停在 `Pending`、旧 Pod 占着卡，形成互相等待；`ProgressDeadlineExceeded` 只报状态，不会自动回滚。

ModelCutover 的做法：每个 release 一个独立 `Deployment`，副本数由控制器直接控制。`Surge` 保留完整旧版，候选在发布预算内起不来即锁定一次有界恢复；资源只够一套时，用户显式选 `ScaleInFirst` 先停旧再起新。

### 1.2 生成式推理不适合按比例混跑
CPU 微服务混跑的前提是接口兼容、响应等价。生成式模型更换权重或量化参数后，同一 prompt 的语气、格式与知识边界都会变化且双方都返回 HTTP 200；多轮会话落在不同版本上会导致行为突变，而网关拿不到错误码。副本数较少时，为版本切换引入额外数据面代理并不划算。

ModelCutover 只做计划内一次性切流（改稳定 `Service` 的 `selector`），不做按比例灰度或长期混跑。

### 1.3 进程存活不等于能够生成 token
权重加载慢、启动路径复杂，TCP 监听与 HTTP 200 都不能证明推理链路可用。ModelCutover 在切流前由控制器直连候选 Pod IP 发起一次短输入真实生成请求（`stream: false`、`max_tokens: 16`），要求正确模型返回非空文本（`text` / `message.content` / `reasoning_content`）或 `usage.completion_tokens > 0` 才算通过。

### 1.4 恢复代价取决于资源，不能承诺固定秒数
重新调度、加载权重并跑通生成远慢于改 selector：
- `Surge` 且尚未提交：旧版完整在跑，切回入口并确认端点即可；
- `ScaleInFirst`：旧版已归零，按冻结基线快照重建、验收、切回，中间存在停机窗口；
- 首次部署失败（无基线）：不虚构回滚，停候选、撤路由并记 `Failed`；
- 恢复本身受阻或超时：保留现场转 `Blocked`，不自动发起第二次恢复。

---

## 2. 整体架构：控制面与数据面解耦

控制器**不在请求链路上**。控制器停止时，已有路由、`Deployment` 与原生探针继续工作，仅新的发布与恢复暂停。

```mermaid
flowchart LR
    subgraph DataPlane["数据面（控制器不在链路上）"]
        Client["客户端 / Ingress / Gateway"] --> Svc["稳定 Service<br/>ClusterIP + 命名端口 http<br/>selector: release=X"]
        Svc --> OldDep["Release A Deployment<br/>(稳定版)"]
        Svc -. "切流后指向" .-> NewDep["Release B Deployment<br/>(候选版)"]
    end

    subgraph ControlPlane["控制面（单轮调谐 Observe → Decide → Apply）"]
        Obs["1. Observe<br/>读 CR / Deploy / Pod / Svc / EndpointSlice<br/>直连候选 PodIP 真实生成验收"]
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

---

## 3. 五个核心模型

### 3.1 四类正交标识（`internal/identity`）

| 标识 | 原像 | 长度 | 回答的问题 | 用途 |
| --- | --- | --- | --- | --- |
| `revision` 短哈希 | 权重 digest 去 `sha256:` 前缀 | 12 | 这个 Pod 跑的是哪份权重？ | 仅写标签用于展示，不判相等 |
| `template-hash` | 有效模板规范化 JSON 的 SHA-256 | 64 | 这个 Deployment 还是我建的那个吗？ | 写注解防内容漂移，参与 `release` |
| `release` | `sha256(digest + "\n" + template-hash)` | 12 | 这是哪个部署单元、Service 该指谁？ | `Deployment` 名后缀、`Service` selector |
| `fingerprint` | revision + template-hash + runtime + GPU 模式/资源名 | 64 | 这次提交跟上次比内容变了没有？ | 判是否开启新发布、是否阻断失败重试 |

- `revision`、`template`、`runtime`、`gpu` 任一变化都会产生新 `release` 与新 `fingerprint`；
- `replicas`、`updateStrategy`、`timeBudget`、`retryToken` 不进指纹，只改它们不会新建 `release`；
- 规范化顺序固定为先 `stripManagedMetadata` 再 `injectRunMetadata`，确保计算幂等且 runtime/GPU 配置参与模板哈希。

### 3.2 三组持久化记录（`api/v1alpha1/records.go`）

控制器随时可能被重启，但 `status` **只持久化现场推导不出来的事实**：
- `status.stable`：最近提交的完整快照（含目标身份、有效模板、runtime 快照、GPU 模式与已确认规模）；
- `status.operation`：本次操作冻结的目标、基线深拷贝（恢复只认它，不读当前 `spec`）、规模、策略、三段期限、切流时刻、恢复记录与结果；
- `status.lastAttempt`：最近一次受理的内容指纹、已消费的 `retryToken`、结果、原因与有界残留摘要。

不落盘「创建中、预热中、缩容中」这类执行阶段——它们每轮直接从 `Deployment / Pod / Service` 现场推导。

### 3.3 一轮三步与单动作不变式（`internal/controller`）

Kubernetes 跨对象没有事务，一轮做两件有因果依赖的事若中途失败会停在半中间状态。因此控制器遵循三条硬约束：
1. **Observe → Decide → Apply** 职责隔离：`Decide` 是纯函数，不读集群、不发 HTTP、不读真实系统时间（时间从 `internal/clock` 注入），可完全离线做表驱动单测；
2. **每轮最多一个资源动作**，且**首个资源副作用前必须先落盘状态**：`ActionAcceptOperation` 与 `ActionBeginRecovery` 均只写 `status`；
3. **单一 status 写入口**：`StatusStore.Apply` 使用 `client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})` 仅发送差异字段并携带 `resourceVersion` 乐观锁，遇到 409 经直读 apiserver 的 `APIReader` 重读并以 10ms→100ms 指数退避重试（最多 5 次）；同时固定 `MaxConcurrentReconciles=1` 串行化本控制器实例的调谐。

### 3.4 决策分支顺序与 12 动作闭集（`internal/controller/decide.go`）

`Decide` 的五个分支按严格优先级判定：
1. `snapshot.Problems` 非空 → `decideBlocked`（归属漂移、内容漂移、端口或接流契约破坏时阻断危险动作）；
2. `operation.Result` 非空 → `decideCleanup`（旧版归零 → 等 Pod 退出 → 删除 Deployment → 释放 operation；零副本无 Pod 仅删对象失败时走收尾豁免，写 `lastAttempt.residue`）；
3. `operation.Recovering()` → `decideRecovery`（按冻结 `Baseline` 恢复，恢复预算独立且一旦锁定不撤销）；
4. `operation.InFlight()` → `decideRollout`（发布期限 → `ScaleInFirst` 停旧 → 创建候选 → 原生就绪 → 验收 → 切流 → 传播等待 → 端点确认 → 提交）；
5. 其余 → `decideIdle`（清理残留 → 失败重试阻断 → 同版规模对齐 → 受理新操作）。

动作闭集共 12 个具名动作（另有 `ActionNone`）：
- **只写 status（7 个）**：`AcceptOperation`、`CommitStable`、`BeginRecovery`、`FinishRecovery`、`RecordFailure`、`FinishOperation`、`UpdateStableReplicas`；
- **写集群资源（5 个，`RequiresResource() == true`）**：`CreateDeployment`、`ScaleDeployment`、`DeleteDeployment`、`SwitchService`、`DetachService`。

### 3.5 `phase` 仅作展示投影（`internal/controller/presentation.go`）

四个 `phase`（`Updating` / `Recovering` / `Ready` / `Blocked`）与四条 `condition`（`Available` / `RolloutSucceeded` / `RecoveryBlocked` / `CleanupBlocked`）全部由决策结果投影生成，不参与任何下一轮业务分支判断。

---

## 4. 关键工程取舍

| 设计点 | 做法 | 原因与代价 |
| --- | --- | --- |
| 稳定入口撤路由 | selector 置为保留值 `reserved-no-release` | 空 selector 在 K8s 中会匹配 namespace 下全部 Pod，语义相反 |
| CRD 模板字段 | 使用 `runtime.RawExtension` 而非 `corev1.PodTemplateSpec` | 将 CRD 体积控制在 ~26KB（后者会膨胀至近 2MB）；模板约束改由 Validating Webhook 与运行时自检兜底 |
| 归属链校验 | `internal/ownerref.ControlledBy` 只认 controller `ownerReference` UID；读 `ReplicaSet` 与 `Secret` 走 `APIReader` | 标签不可信；走缓存 Client 会触发全集群 `list/watch` 引发最小 RBAC 403 与内存膨胀 |
| 垃圾回收 | 不设删除 `finalizer`，`Deployment` 与 `Service` 挂 CR `ownerReference` | 避免控制器异常时阻塞 CR 删除；代价是删除前不保证底层设备已完全释放 |
| 切流完成判据 | 传播等待到期 + `ServiceRelease == target` + `ForeignEndpoints == 0` + `TargetEndpoints == replicas` | 防止 kube-proxy 规则尚未收敛或旧端点仍在接流时提前提交 |
| 验收边界 | 切流前直连 Pod IP 发真实生成请求，结果按 `release + containerID + restartCount` 缓存在内存 | 控制器重启后重新验收，不建持久化进度库；切流后 ReplicaSet 补建 Pod 仅凭原生 `readinessProbe` 接流 |

---

## 5. 与通用方案的对比

| 维度 | Deployment 滚动更新 | 通用渐进式交付工具 | ModelCutover |
| --- | --- | --- | --- |
| 流量切换语义 | 新旧 Pod 混跑，按批次替换 | 按比例或步骤灰度 | 一次性改 selector 指向目标 release，不混跑 |
| 版本身份 | Pod 模板哈希 | Revision 或镜像 tag | 四类标识分离（digest / template-hash / release / fingerprint） |
| 业务就绪判据 | kubelet 探针 | 探针 + 外部指标 | 切流前直连候选 Pod 做真实生成验收 |
| 失败判据 | 进展超时只报状态，不回滚 | 依赖外部指标窗口 | 发布期限到期或验收失败（确定性事实） |
| 失败处理 | 重建旧 ReplicaSet | 缩掉新版本切回 | 一次有界恢复、预算独立；失败内容不自动重发 |
| 数据面侵入 | 无 | 通常依赖网关或网格 | 无，控制器不在请求链路上 |

---

## 6. 明确不做什么与不保证什么

- **不做**：容量规划与调度仿真、切流后外部指标观察与自动回滚、按比例灰度、多机跨节点分布式推理（如 LWS/RBG）、自动扩缩容（如 KEDA）、自研 GPU 虚拟化、版本历史库。
- **不保证**：切流后 ReplicaSet 补建 Pod 逐个再验收；Service 更新瞬间全节点与长连接同时排水；删除 CR 前设备已释放；`Shared` 模式下的显存与故障隔离；控制面端点恢复等价于客户端侧恢复。

---

## 7. 源码导览

| 路径 | 职责 |
| --- | --- |
| `api/v1alpha1/` | CRD Schema（`modelcutover_types.go`）、三组记录（`records.go`）、运行配置（`runtime.go`）、闭集常量（`common.go`）、`RawExtension` 辅助（`template.go`） |
| `internal/controller/` | `reconciler.go`（主流程）、`observe.go`（现场观察与验收）、`decide.go`（纯决策与 12 动作闭集）、`presentation.go`（展示投影）、`apply.go`（资源动作执行）、`status_store.go`（唯一乐观锁写入口）、`watches.go`（事件映射与过滤）、`metrics.go`（4 条 Prometheus 旁路指标） |
| `internal/identity/` | 模板规范化（`canonical.go`）与四类标识计算 |
| `internal/workload/` | `Deployment-per-release` 构建、内容/归属核对、副本调整与 Pod→RS→Deployment 归属链检查 |
| `internal/traffic/` | 稳定 Service 管理、selector 切换、`EndpointSlice` 端点计数与传播等待 |
| `internal/accept/` & `internal/protocol/` | OpenAI 兼容协议封装与直连 PodIP 真实生成验收（含唯一协议字面量边界测试） |
| `internal/auth/` | 版本化 immutable Secret 的 Bearer token 直读 |
| `internal/ownerref/` & `internal/clock/` | controller UID 归属判定与测试时钟注入 |
| `internal/webhook/v1alpha1/` | Validating Admission Webhook（`failurePolicy=Fail`，仅拦主资源 create/update） |
