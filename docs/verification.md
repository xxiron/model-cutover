# 本地 Kubernetes 集群端到端验证记录

本文记录 ModelCutover 在真实本地 Kubernetes 集群上开启 **Validating Admission Webhook** 与 **HTTPS 鉴权 Prometheus 指标端点** 后的完整端到端验证结果。记录仅陈述实测事实与已暴露的边界。

---

## 1. 验证环境与替身说明

| 项 | 配置 |
| --- | --- |
| 集群 | Docker Desktop Kubernetes v1.36.1，单节点 `desktop-control-plane`（12 CPU / 16 GiB） |
| 控制器 | 本地交叉编译 linux/amd64，`FROM scratch`，非 root 运行 |
| 准入 Webhook | 开启（`:9443`），自签 CA 注入 `ValidatingWebhookConfiguration`，`failurePolicy=Fail` |
| 指标端点 | 开启（`:8443` HTTPS），启用 `TokenReview` + `SubjectAccessReview` 鉴权 |
| 指标抓取 | Prometheus 2.45.3，5 秒抓取间隔，ServiceAccount Bearer token + CA 校验 |

- **真实参与链路**：`kube-apiserver`、准入校验链、调度器、`kubelet`、`Deployment / ReplicaSet / Pod`、`Service`、`EndpointSlice`、直连 PodIP 真实 HTTP 生成验收、`ownerReference` 级联 GC、`TokenReview` / `SubjectAccessReview`。
- **受控替身（本地复跑脚本不提交进仓库）**：
  1. 可控假模型服务：实现 `/v1/models` 与 `/v1/chat/completions`，支持注入加载延迟（`LOAD_SECONDS`）与空生成故障（`FAIL_MODE=empty`，返回 HTTP 200 但生成内容为空）；
  2. 假 GPU 设备插件：向 kubelet 注册 8 个 `nvidia.com/gpu` 资源名，容器不实际挂载宿主机显卡。

---

## 2. 九项核心场景实测结果

### 2.1 Validating Admission Webhook 拦截

三条反例均在 `kube-apiserver` 准入链被直接拒绝，对象未落盘；合法 CR 正常放行：

```text
Error from server (Forbidden): error when creating "bad-rev-tag.yaml": admission webhook
"vmodelcutover-v1alpha1.kb.io" denied the request: spec.revision="v1.0" 不是合法的 digest；
只接受 sha256:<64 位小写十六进制>，不接受 tag

Error from server (Forbidden): error when creating "bad-no-startup-probe.yaml": admission webhook
"vmodelcutover-v1alpha1.kb.io" denied the request: 容器 "model" 缺少 startupProbe：模型加载可能很慢，
需要它保护启动阶段

Error from server (Forbidden): error when creating "bad-shared-no-risk.yaml": admission webhook
"vmodelcutover-v1alpha1.kb.io" denied the request: spec.gpu.mode=Shared 需要同时设置
gpu.allowSharedRisk=true：共享模式的显存、算力与故障隔离都不保证，Surge 也不保证候选启动不影响旧版
```

### 2.2 单副本首次部署

```text
19:16:17  创建 CR，webhook 放行
19:16:23  WaitingForCandidate
19:16:26  ServiceSwitched
19:16:30  Committed
19:16:36  Ready / CleanupDone
```

结果：稳定 Service selector 指向 `6f7969b5fc85`，`EndpointSlice` 含 1 个 IPv4 端点；`Available=True`、`RolloutSucceeded=True`；`status.stable` 快照完整。

### 2.3 Surge 换版（A → B）

```text
19:18:03  Accepted
19:18:08  WaitingForCandidate（A、B 两个 release 的 Pod 同时存在）
19:18:11  ServiceSwitched → B
19:18:16  Committed
19:18:20  ResidualResources（旧版 A 归零）
19:18:22  Ready（仅剩 B）
```

验证顺序符合设计：候选全量通过生成验收 → 切流 → 等待传播并确认端点 → 提交 `stable` → 再归零并删除旧版。

### 2.4 验收失败与一次有界恢复

将目标版本 C 注入 `FAIL_MODE=empty`（原生探针通过、HTTP 200，但响应生成内容为空）：

```text
19:19:08  Accepted（目标 C）
19:19:13  候选 C 创建并原生就绪
19:19:16  AcceptanceFailed，锁定进入 Recovering
19:19:27  ResidualResources
19:19:28  RecoverySucceeded（入口保持指向 B）
19:19:59  Blocked / RetryBlocked
```

结果：`status.stable` 保持为 B，`lastAttempt.result=RolledBack`，坏候选未进入稳定入口。

> 现象记录：`19:19:28` 至 `19:19:59` 期间展示为 `Ready`，原因是「同一失败内容阻断重试」在空闲分支求值，恢复收尾清掉 `operation` 后按 30 秒稳态间隔重排，下一轮调谐再投影为 `Blocked / RetryBlocked`。该延迟仅影响展示投影，不会触发重复发布。

### 2.5 ScaleInFirst（先停旧再起新）

```text
19:20:04  Accepted（目标 D，updateStrategy=ScaleInFirst）
19:20:09  旧版 Pod 已退出，集群仅存在候选 release 95911eee2039 的 Pod
19:20:12  ServiceSwitched
19:20:17  Committed
19:20:22  Ready
```

验证旧版归零且 Pod 完全退出后才创建候选 Deployment，符合显式停机窗口预期。

### 2.6 失败内容阻断与 `retryToken` 单次授权

- 重发失败版本 C：恢复完成后停在 `Blocked / RetryBlocked`，未自动重发；
- 仅更新 `spec.retryToken="retry-2"`：立刻受理一次新尝试，再次失败并恢复后回到 `Blocked`，`status.lastAttempt.retryToken="retry-2"`，同一 token 只消费一次。

### 2.7 多副本 Surge 换版（replicas: 1 → 2）

```text
19:21:45  Accepted（目标 E，replicas=2，Surge）
19:21:50  2 个候选 Pod 同时创建并就绪
19:21:52  EndpointSlice 收敛为 2 个 IPv4 地址
19:21:54  ServiceSwitched
19:21:58  Committed
19:22:04  Ready（2 个副本稳定服务）
```

切流前 2 个候选 Pod 全部通过真实生成验收，切流后 `EndpointSlice` 输出：

```text
NAME               ADDRESSTYPE   PORTS   ENDPOINTS                 AGE
fake-model-95xsq   IPv4          8000    10.244.0.22,10.244.0.23   8m7s
```

### 2.8 稳定入口业务请求验证

通过稳定 Service 请求 `/v1/chat/completions` 返回正常生成结果：

```json
{"choices":[{"message":{"content":"hello from fake-model","role":"assistant"},"finish_reason":"stop"}],
 "usage":{"completion_tokens":21}}
```

### 2.9 无 Finalizer 级联回收

确认 CR `metadata.finalizers` 为空；执行 `kubectl delete mc` 后，受管 `Deployment`、`Service`、`Pod`、`EndpointSlice` 均由 Kubernetes GC 级联清理完毕。

---

## 3. Prometheus 指标与鉴权验证

- **鉴权链路**：携带具备 `metrics-reader` 权限的 ServiceAccount token 访问 `:8443/metrics` 返回 `200`（正文 696 行，其中 `modelcutover_*` 18 行）；不带 token 访问同一端点返回 `401`。
- **Prometheus 抓取**：`up{job="modelcutover"} == 1`，全部场景跑完后的指标读数与实际执行次数严格一致：

| PromQL | 实测值 | 对应场景 |
| --- | --- | --- |
| `modelcutover_operation_results_total{result="Succeeded"}` | `5` | 首次部署 A、B、D、E 及删后重建 A |
| `modelcutover_operation_results_total{result="RolledBack"}` | `4` | C 的 3 次失败及 `retryToken` 授权重试失败 |
| `modelcutover_rollout_duration_seconds_count` | `5` | 5 次提交成功发布 |
| `modelcutover_rollout_duration_seconds_sum` | `67.294 s` | 均值约 13.5 s |
| `modelcutover_recovery_duration_seconds_count` | `4` | 4 次自动恢复 |
| `modelcutover_status_writes_total{result="success"}` | `205` | 全程 status patch 写入成功次数 |

---

## 4. 真实集群暴露并修复的典型问题

**问题现象**：初版在真实集群部署后 CR 始终无 `status`，控制器日志持续报错：

```text
replicasets.apps is forbidden: cannot list resource "replicasets" at the cluster scope
```

**根因**：`workload.PodsFor` 沿 `Pod → ReplicaSet → Deployment` 核对归属链时，使用带缓存的 `Client.Get` 读取 `ReplicaSet`。`controller-runtime` 缓存层首次读取会隐式拉起全集群 `ReplicaSet` informer（触发 `list/watch`），超出了最小 RBAC 授权范围。

**修复**：为 `workload.Manager` 注入直读 apiserver 的 `Reader`（`mgr.GetAPIReader()`）按名直读 `ReplicaSet`，不建全集群 informer，同时在 RBAC 中仅补充 `apps/replicasets: get`（见 commit `527da1d`）。

**测试盲区复盘**：`envtest` 中的 client 未启用同等缓存与 RBAC 校验，因此该问题只能在真实集群中暴露。

---

## 5. 本轮未覆盖项

- **真实 GPU / vLLM 推理引擎**：本地 Docker Desktop 集群未配置 NVIDIA container runtime，真实显卡加载与显存竞争行为需在专用 GPU 集群验证；
- **cert-manager 证书自动轮换**：本轮使用自签 CA 固定注入 `caBundle`；
- **ServiceMonitor**：集群未安装 prometheus-operator，本轮使用静态 Prometheus scrape 配置；
- **极端故障边界**：恢复超时、清理预算到期、`lastAttempt.residue` 收尾豁免与多副本 `ScaleInFirst` 目前由离线决策单测覆盖，未在本轮集群实跑中构造。
