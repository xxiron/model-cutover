# ModelCutover

[![Lint](https://github.com/xxiron/model-cutover/actions/workflows/lint.yml/badge.svg)](https://github.com/xxiron/model-cutover/actions/workflows/lint.yml)
[![Tests](https://github.com/xxiron/model-cutover/actions/workflows/test.yml/badge.svg)](https://github.com/xxiron/model-cutover/actions/workflows/test.yml)
![Go](https://img.shields.io/badge/Go-1.26-00ADD8)

运行在 Kubernetes 上的 GPU 模型服务切流控制器，面向单机单卡或多副本的 OpenAI 兼容推理服务。对外地址固定，发布前用真实生成请求验收候选 Pod，失败时按冻结基线恢复一次。`cutover` 指计划内的一次性切换，不做按比例灰度，也不做滚动混流。短名 `mc`。

文档：[设计说明](docs/design.md) · [本地集群验证](docs/verification.md) · [单卡容量参考](docs/capacity-and-cost.md) · [代码索引](docs/code-index.md)

## 为什么不用原生 Deployment 滚动更新

| 问题 | 原生 Deployment | ModelCutover |
| --- | --- | --- |
| 显存不可超卖 | `maxUnavailable=0` 时新 Pod 停在 Pending，旧 Pod 占卡互等；超时只报状态不回滚 | 每个 release 一个 Deployment；`Surge` 超时触发一次有界恢复，资源仅够一套时选 `ScaleInFirst` |
| 生成结果不可混跑 | 新旧副本按批次混流，多轮会话输出变化但 HTTP 都是 200 | 一次性改稳定 Service `selector`，传播等待并确认 `EndpointSlice` 收敛后提交 |
| 端口通不等于能出 token | 仅看 kubelet 探针，权重异常或空输出仍会接流 | 切流前直连候选 Pod IP 发生成请求，校验非空输出或 `completion_tokens > 0` |
| 失败恢复与重复重试 | 需人工介入或持续重建占卡 | 独立恢复预算、只恢复一次；同一失败内容默认阻断，换 `retryToken` 才再试 |

## 做什么

- 每个 release 一个 Deployment；旧版在提交后归零，等 Pod 退出再删除。
- 一个稳定 Service，名字、地址、端口不随版本变化，切流只改 selector 里的 release。
- 验收直连候选 Pod，正确模型返回非空生成才算通过；HTTP 200 和 Pod Running 都不算。
- 更新方式二选一：Surge 保留旧版直到确认，ScaleInFirst 先停旧再起新。
- 失败只恢复一次，恢复预算和发布预算分开算。
- status 只存三组事实：stable、operation、lastAttempt。

控制器不在请求链路上。它停止时，已有路由和 Deployment 继续工作，新的发布和恢复暂停。

## 工作方式

请求链路是客户端到可选 Ingress/Gateway，再到稳定 Service、当前 release 的 Pod、推理引擎。Service 的 targetPort 固定指向命名端口 `http`，所以各版本容器端口可以不同。

每轮调谐做三件事。Observe 读 CR、Deployment、Pod、Service、EndpointSlice，直连候选完成验收；Decide 是纯函数，按现场和三组记录决定下一步，最多产出一个资源动作；Apply 执行动作，并把切流时刻这类事实写回 status。跨对象没有事务，所以一轮只做一个有依赖的动作，中间失败就下一轮重新判断。

```mermaid
flowchart LR
    Client["客户端 / Ingress"] --> Svc["稳定 Service<br/>(命名端口 http)"]
    Svc --> DepA["Release A Deployment"]
    Svc -. "验收通过后切 selector" .-> DepB["Release B Deployment"]

    subgraph Controller["ModelCutover 控制器（不在请求链路上）"]
        Observe["Observe<br/>读现场 + 直连 PodIP 验收"] --> Decide["Decide（纯函数）<br/>最多产出 1 个动作"] --> Apply["Apply + StatusStore<br/>幂等动作 + 乐观锁 MergePatch"]
    end

    Observe -. "POST /v1/chat/completions" .-> DepB
    Apply -. "Switch / Detach selector" .-> Svc
    Apply -. "创建 / 扩缩 / 删除" .-> DepA
    Apply -. "创建 / 扩缩 / 删除" .-> DepB
```

| 更新方式 | 过程 | 代价 |
| --- | --- | --- |
| `Surge`（默认） | 保留完整旧版，创建同规模候选，全部验收后切流，确认端点再提交、清理 | 要容得下新旧两套完整规模 |
| `ScaleInFirst` | 先归零旧版等 Pod 退出，再创建候选、验收、切流 | 更新期间停机，失败恢复是冷启动 |

三组记录只存现场推不出来的事实：stable 是最近提交的完整配置和已确认规模；operation 冻结目标、基线、期限、恢复和清理进度；lastAttempt 记录内容指纹、已消费的重试标识、结果和残留摘要。创建中、预热中这类阶段不落 status。

## 支持范围

支持一或几张完整 GPU、每个 release 一到多个副本；支持外部设备插件或调度后端提供的 MIG 和共享后端；支持 OpenAI 兼容的 `/v1/chat/completions` 与 `/v1/completions`。

不支持跨节点推理、自动扩缩容、按请求比例灰度、无 Kubernetes 的本机运行、自研 GPU 虚拟化。单 Pod 多卡留作后续扩展。

有几件事不保证：

- 切流后由 ReplicaSet 补出的新 Pod 只凭原生 readiness 接流，不会逐个再做真实生成验收；
- Service 更新不等于所有节点、连接和会话同时切换，不承诺零混跑、零请求错误或流式完全排水；
- 删除 CR 依赖 GC，不保证删除前设备已经释放；
- 共享模式只要求显式接受风险，不提供显存或故障隔离。

## 快速开始

准备：

- Kubernetes 集群和 kubectl；
- 节点已安装 GPU 设备插件，整卡模式下 `nvidia.com/gpu` 可用；
- 模型权重已挂好 PVC，控制器只透传模板，不访问 PVC；
- cert-manager 或自签证书，API Server 能访问 webhook Service 的 9443。

不需要给节点打显存标签。容量和放置交给调度器与外部后端。

安装控制器：

```bash
kubectl config current-context
make docker-build IMG=<registry>/model-cutover:dev
make docker-push  IMG=<registry>/model-cutover:dev
make deploy       IMG=<registry>/model-cutover:dev

kubectl -n model-cutover-system rollout status deployment/model-cutover-controller-manager --timeout=180s
```

Kind 集群可以先 `kind load docker-image <registry>/model-cutover:dev --name=<集群名>` 再 deploy。

部署模型，完整样例见 `config/samples/modelcutover_v1alpha1_modelcutover.yaml`：

```yaml
apiVersion: modelcutover.model-cutover.io/v1alpha1
kind: ModelCutover
metadata:
  name: qwen2-7b
spec:
  revision: "sha256:<64 位小写十六进制>"
  replicas: 1
  servicePort: 8000
  updateStrategy: Surge
  runtime:
    protocol: openai
    model: qwen2-7b
    path: /v1/chat/completions
    port: 8000
  gpu:
    mode: Exclusive
  timeBudget:
    rolloutSeconds: 1800
    recoverySeconds: 900
    cleanupSeconds: 300
    propagationSeconds: 10
  template:
    spec:
      containers:
        - name: vllm
          image: vllm/vllm-openai:v0.11.0
          args: ["--model=/models/qwen2-7b", "--port=8000", "--served-model-name=qwen2-7b"]
          ports:
            - name: http
              containerPort: 8000
          startupProbe:
            httpGet: { path: /v1/models, port: http }
            periodSeconds: 10
            failureThreshold: 120
          readinessProbe:
            httpGet: { path: /v1/models, port: http }
            periodSeconds: 5
          resources:
            limits:   { nvidia.com/gpu: 1 }
            requests: { nvidia.com/gpu: 1 }
```

```bash
kubectl apply -f config/samples/modelcutover_v1alpha1_modelcutover.yaml
kubectl get mc qwen2-7b -w
```

第一次发布完成后这样看状态和验证服务：

```bash
kubectl get mc qwen2-7b -o jsonpath='{.status.phase}{"\n"}{.status.reason}{"\n"}'
kubectl get deploy,svc -l model-cutover/name=qwen2-7b
kubectl get endpointslice -l kubernetes.io/service-name=qwen2-7b
kubectl get events --field-selector involvedObject.name=qwen2-7b --sort-by=.lastTimestamp

kubectl port-forward svc/qwen2-7b 8000:8000
curl -s http://127.0.0.1:8000/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -d '{"model":"qwen2-7b","messages":[{"role":"user","content":"hi"}],"max_tokens":32}'
```

port-forward 一般只绑到一个 Pod，Pod 更换后要重连。它适合验证服务本身，不能用来证明切流无感。集群内用 Service DNS，远程走已有网关。

## 配置与更新

| 字段 | 默认 | 说明 |
| --- | --- | --- |
| `revision` | 必填 | 权重 digest，只接受 `sha256:<64 位小写十六进制>` |
| `template` | 必填 | 必须声明 `http` 命名端口、`startupProbe`、`readinessProbe`；`restartPolicy` 只能空或 `Always`；不能写 `nodeName` |
| `replicas` | `1` | 至少 1，只改它不产生新 release |
| `servicePort` | `8000` | 入口对外端口，创建后固定；改它会被判成配置错误，需要重建 Service |
| `runtime.protocol` | `openai` | 目前只支持 OpenAI 兼容 |
| `runtime.model` | 空 | 留空时从 `/v1/models` 唯一发现，多个模型必须显式指定 |
| `runtime.path` | `/v1/chat/completions` | 真实生成验收使用的路径 |
| `runtime.port` | `8000` | 容器内推理端口，必须与模板里的 `http` 端口一致 |
| `runtime.authSecretRef` | 空 | 同 namespace 的 immutable Secret，需要 `token` 键；只存引用 |
| `updateStrategy` | `Surge` | `Surge` 或 `ScaleInFirst` |
| `gpu.mode` | `Exclusive` | `Exclusive`、`MIG` 或 `Shared`；资源量仍写在模板里 |
| `gpu.backend` | 空 | 外部设备插件或调度后端标识 |
| `gpu.allowSharedRisk` | `false` | `Shared` 模式必须显式置 `true` |
| `timeBudget.rolloutSeconds` | `1800` | 发布期限，包含调度、启动、验收、切流和传播等待 |
| `timeBudget.recoverySeconds` | `900` | 恢复期限，从锁定恢复起算，和发布预算独立 |
| `timeBudget.cleanupSeconds` | `300` | 收尾期限，从结果确定起算 |
| `timeBudget.propagationSeconds` | `10` | 切流后等 kube-proxy 传播的时间 |
| `retryToken` | 空 | 不改内容，只授权同一内容再试一次 |

`revision`、`template`、`runtime`、`gpu` 变化会产生新 release，它们都进内容指纹和模板哈希。`replicas`、`updateStrategy`、`timeBudget`、`retryToken` 不进指纹。无操作且内容与 stable 相同时只对齐副本，规模收敛后更新 stable 的已确认规模。

发布期间改 spec 不会打断当前操作：目标已经冻结，等这次操作结束才会读最新配置。

同一内容失败后不会自动重发。改内容，或者换一个 `retryToken` 再试：

```bash
kubectl patch mc qwen2-7b --type=merge -p '{"spec":{"retryToken":"retry-2"}}'
```

## 排障与清理

```bash
kubectl describe mc qwen2-7b
kubectl get mc qwen2-7b -o jsonpath='{.status.operation}{"\n"}'
kubectl get mc qwen2-7b -o jsonpath='{.status.lastAttempt}{"\n"}'
kubectl -n model-cutover-system logs deployment/model-cutover-controller-manager -f
```

phase 有四个值：Updating 表示发布进行中；Recovering 表示正在按固定基线恢复；Ready 表示没有进行中的操作且稳定版本就位；Blocked 表示需要人工处理。conditions 有四条：Available 看入口有没有可接流端点，RolloutSucceeded 是最近一次发布结果，RecoveryBlocked 和 CleanupBlocked 分别表示恢复、清理受阻。

| 现象 | 先看什么 |
| --- | --- |
| 一直 Updating，候选不 Ready | Pod 是否调度成功、镜像能否拉取、探针是否通过 |
| 验收失败转 Recovering | `status.lastAttempt.reason` 和事件，区分网络不通、401/403、模型 id 错误、空生成 |
| Blocked + OwnershipDrift | 同名 Service 或 Deployment 不归这个 CR，先人工核对 |
| Blocked + ContentDrift | 受管 Deployment 的 template-hash 或 selector 被外部改过 |
| Blocked + RetryBlocked | 同一内容上次失败，换 `retryToken` 或改内容 |
| CleanupBlocked | 旧版归零或删除受阻；清理期限到了控制器不再重试，看 `lastAttempt.residue` |
| InvalidConfiguration | 模板缺 `http` 端口或探针、端口与 `runtime.port` 不一致，或 Service 端口被改过 |

指标只有四条：`modelcutover_rollout_duration_seconds`、`modelcutover_recovery_duration_seconds`、`modelcutover_operation_results_total{result}`、`modelcutover_status_writes_total{result}`。控制面端点恢复不等于所有客户端恢复，可用性结论要客户端侧测。

删除：

```bash
kubectl delete mc qwen2-7b     # Service 和 Deployment 由 ownerReference 级联回收
make undeploy                  # 删除控制器
make uninstall                 # 删除 CRD 和全部 ModelCutover
```

## 验证与文档

- 单元测试与 `envtest`：仓库包含 82 个单元测试（覆盖离线决策、标识计算、验收、准入校验与 `StatusStore` 乐观锁 409 重试）及 `envtest` 冒烟用例，CI 运行 `lint` 与 `go test -race ./...`。
- 本地集群实跑：在本地 Kubernetes 集群上开启准入 webhook（`failurePolicy=Fail`）与 HTTPS 鉴权（`TokenReview` / `SubjectAccessReview`）指标抓取，跑过首次部署、单/多副本 Surge 换版、`ScaleInFirst`、验收失败恢复、`retryToken` 阻断与 GC 回收（模型服务与 GPU 设备插件使用本地替身）。

延伸阅读：

- [docs/design.md](docs/design.md)：设计说明、控制面模型、设计取舍与源码导览；
- [docs/verification.md](docs/verification.md)：本地 K8s 集群实跑记录、未覆盖项与调试过程发现的问题；
- [docs/capacity-and-cost.md](docs/capacity-and-cost.md)：单卡 vLLM 实测吞吐与副本数估算参考；
- [docs/code-index.md](docs/code-index.md)：按文件与符号整理的代码索引，含调用链、动作闭集与按任务找代码。

API 版本是 v1alpha1，先在测试集群验证。
