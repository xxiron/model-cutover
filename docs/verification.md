# 本地 Kubernetes 集群验证记录

本文记录 ModelCutover 在本地 Docker Desktop Kubernetes 集群上开启准入 webhook 与 Prometheus 指标端点后的实跑结果。记录只写跑出来的事实和未覆盖项。

## 1. 环境与替身

| 项 | 配置 |
| --- | --- |
| 集群 | Docker Desktop Kubernetes v1.36.1，单节点 `desktop-control-plane`（12 CPU / 16 GiB） |
| 控制器 | 本地交叉编译 linux/amd64，`FROM scratch`，非 root 运行 |
| 准入 Webhook | 开启（`:9443`），自签 CA 注入 `ValidatingWebhookConfiguration`，`failurePolicy=Fail` |
| 指标端点 | 开启（`:8443` HTTPS），启用 `TokenReview` + `SubjectAccessReview` 鉴权 |
| 指标抓取 | Prometheus 2.45.3，5 秒抓取间隔，ServiceAccount Bearer token + CA 校验 |

集群实际参与的部分：`kube-apiserver`、准入链、调度器、`kubelet`、`Deployment / ReplicaSet / Pod`、`Service`、`EndpointSlice`、直连 PodIP 的 HTTP 生成验收、`ownerReference` 级联回收、`TokenReview` 与 `SubjectAccessReview`。

替身（复跑脚本与假服务不提交进仓库）：

- 假模型服务：实现 `/v1/models` 与 `/v1/chat/completions`，支持注入加载延迟（`LOAD_SECONDS`）与空生成故障（`FAIL_MODE=empty`，返回 HTTP 200 但生成内容为空）；
- 假 GPU 设备插件：向 kubelet 注册 8 个 `nvidia.com/gpu` 资源名，容器不碰宿主机显卡。

## 2. 验证场景与结果

### 2.1 准入 Webhook 拦截

三条反例在 `kube-apiserver` 准入链里直接被拒绝，对象没有落盘；合法 CR 正常放行：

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

稳定 Service selector 指向 `6f7969b5fc85`，`EndpointSlice` 含 1 个 IPv4 地址；`Available=True`、`RolloutSucceeded=True`；`status.stable` 快照齐全。

### 2.3 Surge 换版（A → B）

```text
19:18:03  Accepted
19:18:08  WaitingForCandidate（A、B 两个 release 的 Pod 同时存在）
19:18:11  ServiceSwitched → B
19:18:16  Committed
19:18:20  ResidualResources（旧版 A 归零）
19:18:22  Ready（仅剩 B）
```

顺序符合设计：候选通过验收 → 切流 → 等待传播并确认端点 → 提交 `stable` → 再归零并删除旧版。

### 2.4 验收失败与一次有界恢复

给目标版本 C 注入 `FAIL_MODE=empty`（探针通过、HTTP 200，但生成内容为空）：

```text
19:19:08  Accepted（目标 C）
19:19:13  候选 C 创建并就绪
19:19:16  AcceptanceFailed，进入 Recovering
19:19:27  ResidualResources
19:19:28  RecoverySucceeded（入口仍在 B）
19:19:59  Blocked / RetryBlocked
```

`status.stable` 保持为 B，`lastAttempt.result=RolledBack`，坏候选没有留在入口上。

现象说明：`19:19:28` 到 `19:19:59` 之间展示为 `Ready`。原因是「同一失败内容阻断重试」在空闲分支求值，恢复结束清空 `operation` 后按 30 秒稳态间隔重排，下一轮调谐才把 phase 投影成 `Blocked / RetryBlocked`。这只影响展示时机，不会触发重复发布。

### 2.5 ScaleInFirst（先停旧再起新）

```text
19:20:04  Accepted（目标 D，updateStrategy=ScaleInFirst）
19:20:09  旧版 Pod 已退出，集群里只剩候选 release 95911eee2039 的 Pod
19:20:12  ServiceSwitched
19:20:17  Committed
19:20:22  Ready
```

旧版 Pod 退出发生在候选创建之前，符合先停旧再起新的停机窗口预期。

### 2.6 失败内容阻断与 `retryToken` 授权

- 再发一次失败版本 C：恢复完成后停在 `Blocked / RetryBlocked`，没有自动重发；
- 只改 `spec.retryToken="retry-2"`：受理一次新操作，再次失败并恢复后回到 `Blocked`，`status.lastAttempt.retryToken="retry-2"`，同一 token 只消费一次。

### 2.7 多副本 Surge 换版（replicas: 1 → 2）

```text
19:21:45  Accepted（目标 E，replicas=2，Surge）
19:21:50  2 个候选 Pod 同时存在并就绪
19:21:52  EndpointSlice 有 2 个 IPv4 地址
19:21:54  ServiceSwitched
19:21:58  Committed
19:22:04  Ready（2 个副本）
```

切流前 2 个候选 Pod 全部通过生成验收，切流后 `EndpointSlice` 输出：

```text
NAME               ADDRESSTYPE   PORTS   ENDPOINTS                 AGE
fake-model-95xsq   IPv4          8000    10.244.0.22,10.244.0.23   8m7s
```

### 2.8 稳定入口请求验证

通过稳定 Service 请求 `/v1/chat/completions` 返回：

```json
{"choices":[{"message":{"content":"hello from fake-model","role":"assistant"},"finish_reason":"stop"}],
 "usage":{"completion_tokens":21}}
```

### 2.9 无 Finalizer 级联回收

CR 的 `metadata.finalizers` 为空；`kubectl delete mc` 后，受管 Deployment、Service、Pod、EndpointSlice 均被 Kubernetes GC 清掉。

## 3. Prometheus 指标与鉴权

携带具备 `metrics-reader` 权限的 ServiceAccount token 访问 `:8443/metrics` 返回 `200`（正文 696 行，其中 `modelcutover_*` 18 行）；不带 token 访问同一端点返回 `401`。

Prometheus 里 `up{job="modelcutover"} == 1`，全部场景跑完后的指标读数与实际执行次数一致：

| PromQL | 实测值 | 对应场景 |
| --- | --- | --- |
| `modelcutover_operation_results_total{result="Succeeded"}` | `5` | 首次部署 A、B、D、E 及删后重建 A |
| `modelcutover_operation_results_total{result="RolledBack"}` | `4` | C 的 3 次失败及 `retryToken` 授权重试失败 |
| `modelcutover_rollout_duration_seconds_count` | `5` | 5 次提交成功发布 |
| `modelcutover_rollout_duration_seconds_sum` | `67.294 s` | 均值约 13.5 s |
| `modelcutover_recovery_duration_seconds_count` | `4` | 4 次自动恢复 |
| `modelcutover_status_writes_total{result="success"}` | `205` | 全程 status patch 写入成功次数 |

## 4. 本地集群实跑发现并修复的问题

现象：初版在本地集群部署后 CR 一直没有 `status`，控制器日志反复报错：

```text
replicasets.apps is forbidden: cannot list resource "replicasets" at the cluster scope
```

原因：`workload.PodsFor` 沿 `Pod → ReplicaSet → Deployment` 核对归属链时，用了带缓存的 `Client.Get` 读 `ReplicaSet`。`controller-runtime` 缓存层首次读取会拉起全集群 `ReplicaSet` informer（触发 `list/watch`），超出了最小 RBAC 权限。

修复：为 `workload.Manager` 注入直读 apiserver 的 `Reader`（`mgr.GetAPIReader()`）按名直读 `ReplicaSet`，不建全集群 informer，同时在 RBAC 中只补 `apps/replicasets: get`（commit `527da1d`）。

为什么 `envtest` 没抓到：`envtest` 里的 client 没有这套缓存层，也不校验 RBAC，这条路径在单测里不会失败。

## 5. 本轮未覆盖项

- 真实 GPU 与 vLLM 推理引擎：本地 Docker Desktop 集群没有配置 NVIDIA container runtime，真实显卡加载与显存行为需在专用 GPU 集群验证；
- cert-manager 证书自动轮换：本轮用自签 CA 固定注入 `caBundle`；
- ServiceMonitor：集群没有安装 prometheus-operator，本轮用静态 Prometheus scrape 配置；
- 部分边界场景：恢复超时、清理预算到期、`lastAttempt.residue` 收尾豁免与多副本 `ScaleInFirst` 目前由离线决策单测覆盖，未在本轮实跑中构造。
