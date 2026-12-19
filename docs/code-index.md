# ModelCutover 代码索引

按 `main` 分支当前结构整理。行号会随改动漂移，所以这里用文件名与符号定位；设计动机看
[design.md](design.md)，实跑结果看 [verification.md](verification.md)。

## 目录

```
cmd/main.go                 进程入口：manager 装配、flag、webhook 与指标开关
api/v1alpha1/               CRD 类型、三组记录、取值闭集、模板 helper
internal/controller/        Observe → Decide → Apply 三步循环
internal/identity/          四类标识与模板规范化
internal/workload/          每个 release 一个 Deployment
internal/traffic/           稳定 Service、端点计数、传播等待
internal/accept/            真实生成验收
internal/protocol/          OpenAI 兼容协议与错误分类
internal/auth/              Secret 里的 Bearer token
internal/webhook/v1alpha1/  准入校验
internal/clock/             可注入时钟
internal/ownerref/          controller ownerReference 判定
config/                     CRD、RBAC、manager、webhook、Prometheus 清单
hack/                       生成与测试脚本
docs/                       设计、验证、容量与本文档
```

## 一轮调谐的调用链

入口是 `Reconciler.Reconcile`，固定五步，没有隐藏的中间层：

| 步骤 | 代码 | 读什么 | 产出 |
| --- | --- | --- | --- |
| 读 CR | `StatusStore.Get` | apiserver | 最新对象 |
| 观察 | `Observer.Observe` | Deployment、Pod、Service、EndpointSlice，并对候选发真实生成请求 | `Snapshot` |
| 决策 | `Decide` | 只读 `Snapshot` 与注入时钟 | `Decision`：一个动作 + 完整目标 status + 事件 |
| 执行 | `Applier.Apply` | `Decision.Action` | 至多一个资源动作 |
| 落盘 | `StatusStore.Apply` | 目标 status | 带乐观锁的 status merge patch |

之后是旁路的 `Metrics.observe` 与 Event 发送。`Reconcile` 不返回 error 交给框架无限退避，
所有失败都落到 status 并按 `RequeueAfter` 重排：操作中 5 秒，空闲 30 秒。

三条不变式：

- 每轮最多一个资源动作；
- 第一个资源副作用之前，操作已经被持久化（`AcceptOperation`、`BeginRecovery` 只写 status）；
- status 只有 `StatusStore.Apply` 一个写入口。

## controller 包

| 文件 | 职责 | 关键符号 |
| --- | --- | --- |
| `reconciler.go` | 串流程、RBAC marker、事件源注册、Apply 失败的处理 | `Reconciler`、`Reconcile`、`NewReconciler`、`SetupWithManager`、`reportApplyError` |
| `observe.go` | 把现场读成 `Snapshot`，完成两路验收（目标与基线） | `Snapshot`、`DeploymentView`、`AcceptanceReport`、`Observer.Observe`、`acceptForRelease` |
| `decide.go` | 纯函数决策，产出 12 个动作之一 | `Decide`、`ActionKind`、`Decision`、`decideRollout`、`decideRecovery`、`decideCleanup`、`decideIdle` |
| `apply.go` | 执行 5 类资源动作，把切流时刻写回 status | `Applier.Apply`、`createDeployment`、`switchService`、`recordSwitchTime` |
| `presentation.go` | 投影 phase、reason、conditions 与收尾豁免 | `setPhaseForResult`、`setConditions`、`finishWithResidue`、`blockedStatusForApplyError` |
| `status_store.go` | status 唯一写入口，409 重读重试 | `StatusStore.Apply`、`conflictBackoff` |
| `watches.go` | 只按 generation 与 retryToken 唤醒，Pod/EndpointSlice 映射回 CR | `modelCutoverPredicate`、`podToModelCutover` |
| `events.go` | `events.k8s.io/v1` 事件出口 | `EventRecorder.Emit` |
| `evidence.go` | 验收结论的内存缓存，绑定 Pod UID、容器 ID 与重启次数 | `acceptanceCache` |
| `metrics.go` | 四条 Prometheus 指标，旁路 | `Metrics.observe` |

### Decide 的分支顺序

顺序是硬约束，写在 `Decide` 里：

1. `Problems` 非空 → 阻断（归属漂移、内容漂移、配置错误）；
2. 操作已有结果 → 收尾清理，超期则置 `CleanupBlocked`；
3. 操作已锁定恢复 → 按基线收敛；
4. 操作进行中 → 继续冻结目标（创建、等就绪、验收、切流、传播、提交）；
5. 空闲 → 先清残留、再判失败阻断，最后受理新内容。

### 动作闭集

只写 status 的 7 个：`AcceptOperation`、`CommitStable`、`BeginRecovery`、`FinishRecovery`、
`RecordFailure`、`FinishOperation`、`UpdateStableReplicas`。

需要 `Applier` 的 5 个：`CreateDeployment`、`ScaleDeployment`、`DeleteDeployment`、
`SwitchService`、`DetachService`。`ActionNone` 表示这一轮没有资源动作。

### 展示层

phase 只由 `presentation.go` 生成，不驱动业务分支。四条 condition 在 `setConditions` 里算：
`Available`（有目标端点且没有外来端点）、`RolloutSucceeded`（看 `lastAttempt.result`）、
`RecoveryBlocked`、`CleanupBlocked`。

## api/v1alpha1

| 文件 | 内容 |
| --- | --- |
| `modelcutover_types.go` | `ModelCutoverSpec`、`GPUSpec`、`TimeBudget`、status 与列表类型，以及各 `*OrDefault` |
| `records.go` | 三组记录：`StableRecord`、`OperationRecord`、`AttemptRecord`，以及 `RecoveryRecord`、`TargetRecord` |
| `runtime.go` | `RuntimeSpec` 与 `RuntimeSnapshot` 的双向转换 |
| `template.go` | `RawExtension` 与 `PodTemplateSpec` 互转、命名端口读取、`ValidateServingContract` |
| `common.go` | Phase、UpdateStrategy、GPUMode、OperationResult、Reason、Condition、标签注解、默认值闭集 |
| `zz_generated.deepcopy.go` | 生成物，不要手改 |

判断口径：比「同一个模型」用 revision digest，比「同一个部署单元」用 release，
比「要不要重试」用 fingerprint。三者都不相等。

## 支撑包

| 包 | 职责 | 关键符号 |
| --- | --- | --- |
| `identity` | 规范化模板并算四类标识；runtime 与 GPU 配置进模板注解，所以改它们会产生新 release | `EffectiveTemplate`、`ShortDigest`、`NewOperationID` |
| `workload` | Deployment 的创建、归属校验、扩缩容、删除；Pod 归属沿 ReplicaSet UID 链核对 | `Manager.Ensure`、`Build`、`PodsFor`、`DeploymentName` |
| `traffic` | 稳定 Service 的创建与 selector 切换、端点计数、传播等待 | `Manager.Ensure`、`SwitchTo`、`Detach`、`CountEndpoints`、`PropagationWait` |
| `accept` | 直连 PodIP 发一次生成请求，失败分八类 | `Verifier`、`HTTPVerifier.Verify`、`Failure*` |
| `protocol` | OpenAI 兼容请求构造、`/v1/models` 发现、错误分类、HTTP 客户端 | `BuildBody`、`Completion`、`ModelIDs`、`Classify` |
| `auth` | 从 immutable Secret 读 token，60 秒缓存 | `FromSecret.Token` |
| `webhook/v1alpha1` | 准入校验：digest 格式、副本下限、策略、runtime、GPU 共享风险、探针契约 | `ModelCutoverValidator`、`validateSpec` |
| `clock` | 真实时钟与测试时钟 | `Clock`、`Fake` |
| `ownerref` | 判断对象是否由本 CR 控制 | `ControlledBy` |

验收细节：并发上限 4，每个候选只要求能生成（`max_tokens=16`、prompt `Say hi.`），
单次超时取发布预算与 30 秒的较小值。验收结论不落盘，控制器重启后重新验收。

## 资源与命名

| 对象 | 命名 | 说明 |
| --- | --- | --- |
| Deployment | `<cr>-<release>` | 一个 release 一个，selector 固定为本 release |
| Service | `<cr>` | 名字与 ClusterIP 不随版本变化，`targetPort` 固定写命名端口 `http` |
| Service selector | `model-cutover/name` + `model-cutover/release` | 切流只改 release；未接流时用保留值 `reserved-no-release` |

标签与注解：`model-cutover/name`、`model-cutover/revision`、`model-cutover/release`；
注解有 `revision-digest`、`template-hash`、`operation-id`、`runtime-config`、`gpu-config`。

没有 finalizer：Deployment 与 Service 挂 CR 的 controller ownerReference，删除交给 GC。

## 测试地图

| 文件 | 覆盖 |
| --- | --- |
| `internal/controller/decide_test.go` | 决策全部分支，表驱动，纯函数 |
| `internal/controller/observe_test.go` | 发布期按冻结目标验收、稳态跳过多余探测 |
| `internal/controller/status_store_test.go` | 乐观锁下的并发写入与 409 重试 |
| `internal/controller/controller_envtest_test.go` | envtest 冒烟：受理 → 建 Service/Deployment → 归属阻断 |
| `internal/controller/suite_test.go` | envtest 启动、假验收器、测试时钟 |
| `internal/identity/identity_test.go` | 四类标识、规范化幂等、GPU 资源名 |
| `internal/workload/deployment_test.go` | 创建、内容漂移、归属冲突、Pod 就绪默认状态与归属链 |
| `internal/traffic/manager_test.go` | selector 切换、保留 selector、端口校验、端点计数 |
| `internal/accept/accept_test.go` | 八类失败分类与成功判定 |
| `internal/protocol/protocol_test.go` | 请求构造、错误分类、空生成判定 |
| `internal/auth/token_test.go` | Secret 读取与 TTL 缓存 |
| `internal/webhook/v1alpha1/modelcutover_webhook_test.go` | 合法与非法 spec |
| `api/v1alpha1/runtime_test.go` | runtime 快照往返 |
| `internal/ownerref/ownerref_test.go` | 归属判定 |
| `internal/clock/clock_test.go` | 假时钟快进与定点设置 |

跑测试：`make test`，或 Windows 上 `pwsh -File .\hack\ps1\test.ps1`（转发到 WSL 里的
`hack/bash/test.sh`）。envtest 需要 `bin/k8s/<version>/` 下的 etcd、kube-apiserver、kubectl。

## 配置、脚本与生成物

`config/` 下都是 kustomize 清单：`crd/`（CRD）、`rbac/`（manager-role、metrics 相关角色）、
`manager/`（Deployment 与 SA）、`webhook/`（ValidatingWebhookConfiguration 与 Service）、
`default/`（组合与 patch）、`prometheus/`（ServiceMonitor）、`samples/`（示例 CR）。

`hack/` 里是生成与测试脚本：`ps1/gen.ps1`（等价 `make manifests generate`）、
`ps1/test.ps1`、`ps1/verify.ps1`、`bash/test.sh`、`bash/fetch-envtest.sh`。

生成物不要手改：`config/crd/bases/*.yaml`、`config/rbac/role.yaml`、
`config/webhook/manifests.yaml`、`**/zz_generated.*.go`、`PROJECT`。
重新生成：

```bash
make manifests generate
```

## 按任务找代码

| 想改的行为 | 先看 |
| --- | --- |
| 发布会话的阶段推进、超时、ScaleInFirst 顺序 | `internal/controller/decide.go` |
| 现场怎么读、验收什么时候算完成 | `internal/controller/observe.go` |
| 动作执行失败怎么展示、收尾豁免 | `internal/controller/apply.go`、`presentation.go` |
| status 冲突与并发写 | `internal/controller/status_store.go` |
| 标识算法、模板哈希口径 | `internal/identity/identity.go`、`canonical.go` |
| Deployment 名、selector、归属链 | `internal/workload/deployment.go` |
| 入口切换与端点判定 | `internal/traffic/manager.go` |
| 验收请求内容与失败分类 | `internal/accept/accept.go`、`internal/protocol/` |
| CRD 字段与默认值 | `api/v1alpha1/*_types.go`、`common.go` |
| 准入规则 | `internal/webhook/v1alpha1/modelcutover_webhook.go` |
| 指标定义 | `internal/controller/metrics.go` |

## 已知边界

- `test/` 是本地空目录，不在版本库里；仓库没有 e2e 代码。
- 验收缓存只在内存，节点或控制器重启后要重新验收一遍。
- 指标端默认关闭（`--metrics-bind-address=0`），开启需要证书与 `metrics-reader` 授权。
- 单 Pod 多卡、自动扩缩容、按比例灰度都不在范围内，见 [design.md](design.md) 第 6 节。
