# model-cutover - AI Agent Guide

先读 `README.md` 与 `docs/design.md`：架构、状态语义、配置项都在那里。设计口径与代码不一致时，以代码注释和
`internal/controller/decide.go` 的实际分支为准；本地集群验证记录见 `docs/verification.md`。

## 当前架构（改代码前先看这段）

一轮调谐固定三步，对应三个函数，不建立额外框架：

| 文件 | 职责 |
| --- | --- |
| `internal/controller/observe.go` | Observe：读 CR、Deployment、Pod、Service、EndpointSlice，并完成真实生成验收 |
| `internal/controller/decide.go` | Decide：**纯函数**，只读 Snapshot 与注入时钟，产出「一个动作 + 完整目标 status」 |
| `internal/controller/presentation.go` | 展示投影：phase、reason、conditions、阻断状态、收尾豁免 |
| `internal/controller/apply.go` | Apply：校验前置条件后执行幂等动作，把执行中得到的事实补回 status |
| `internal/controller/reconciler.go` | 串联三步、发 Event、写 status、估算下次重排 |

核心不变式：

- **每轮最多一个资源动作**。跨对象没有事务，所以一轮只做一个有因果依赖的动作。
- **首个资源副作用前必须有持久化记录**：`ActionAcceptOperation` / `ActionBeginRecovery` 都是只写 status 的动作。
- **status 只有一个写入口**：`StatusStore.Apply`，用带乐观锁的 merge patch（`MergeFromWithOptimisticLock`）发送差异字段，409 时通过 `APIReader` 重读并退避重试。
- **决策不读集群、不发 HTTP、不读真实时间**。验收在 Observe 里做，时间从 `internal/clock` 取。
- **没有删除 finalizer**：Service 与 Deployment 都挂 CR 的 controller ownerReference，删除交给 Kubernetes GC。

## 三组持久化记录

`status.stable`、`status.operation`、`status.lastAttempt` 是唯一可以持久化的事实来源：

- `stable`：最近提交的完整快照（revision、release、template-hash、模板、runtime、GPU 模式、已确认规模）；
- `operation`：冻结的目标、基线、规模、策略、发布期限、切流时刻、恢复决定、清理期限与结果；
- `lastAttempt`：最近一次受理的内容指纹、已消费的重试标识、结果、有界残留摘要。

不保存「创建中、预热中、缩容中」这类执行阶段：它们都能从 Deployment / Pod / Service 现场推导出来。

## 四类标识不许混用

见 `internal/identity`：

| 名字 | 原像 | 长度 | 用途 |
| --- | --- | --- | --- |
| `revision` 短哈希 | 权重 digest（去掉 `sha256:` 前缀） | 12 | 只写标签，仅展示 |
| `template-hash` | 有效模板规范化 JSON | 64 | 写注解，也参与 release |
| `release` | digest + template-hash | 12 | selector、Deployment 名后缀 |
| `fingerprint` | revision + template-hash + runtime + GPU 模式 | 64 | 判断「是不是同一份内容」 |

判断「是不是同一个模型」比 digest，判断「是不是同一个部署单元」比 release，
判断「要不要发布 / 要不要阻断重试」比 fingerprint。

## 工程约定

### 时间不许直接用 `time.Now`
一律从 `internal/clock` 注入的 `Clock` 取，否则 envtest 里一条「发布期限到期」用例要真等半小时。

### 验收必须是接口
`internal/accept.Verifier` 是接口。envtest 里 Pod 拿不到 IP（没有 kubelet/CNI），
真探测会把所有候选判成未通过，发布流程一步都推不动。

### 模板字段是 RawExtension，不是 PodTemplateSpec
`spec.template` 与 status 里的模板快照都是 `runtime.RawExtension`。
换成 `corev1.PodTemplateSpec` 会让 CRD 从 26KB 涨到近 2MB。读写用 `api/v1alpha1/template.go` 的 helper。

### Service 用命名端口
`spec.runtime.port` 是容器内端口，Service 的 `targetPort` 固定写 `http` 这个命名端口。
模板必须声明名为 `http` 的容器端口，且值等于 `runtime.port`，webhook 会校验。

### 原生探针就是接流契约
没有自定义 readiness gate。模板必须提供 `startupProbe` 与 `readinessProbe`，
webhook 会拒绝缺少它们的 CR。控制器只保证「切流前那次验收」，之后的替换 Pod 仅凭原生 readiness 接流。

### 指标是旁路
`internal/controller/metrics.go` 只有四条指标，注册在 controller-runtime 的全局 registry 上，
打点失败不影响业务。默认 `--metrics-bind-address=0`，即不对外暴露；要开就同时配 `:8443`、
`--metrics-secure`、证书和 `metrics-reader` 授权，认证由 apiserver 的 TokenReview 完成。

## 本工程的四个环境约束

### 1. Windows 上没有 make
Makefile 依赖 bash 的 `SHELL` 和 `ln -sf`。Windows 下用：

```powershell
pwsh -File .\hack\ps1\gen.ps1        # 等价 make manifests generate（需要 PATH 上有 controller-gen）
pwsh -File .\hack\ps1\test.ps1       # 等价 make test（自动转发到 WSL）
pwsh -File .\hack\ps1\verify.ps1     # 提交前跑这一条
```

Linux/WSL 里仍然可以直接 `make`。

### 2. envtest 在 Windows 上编译不过
controller-runtime v0.25.0 的 `pkg/internal/testing/process` 里 `signalProcess` 在 Windows 构建下重复声明，
`go vet ./...` 会直接失败。**这不是本工程的 bug**，不要试图改依赖。
- Windows：`go build ./...` + 排除 `internal/controller` 的 `go vet`；
- 测试：`hack/ps1/test.ps1` 转发到 WSL 里的 `hack/bash/test.sh`。

### 3. controller-gen 在 Windows 上不认 `paths=./...`
本仓库的 `bin/controller-gen-v0.22.0` 是 Linux 可执行文件，生成命令要在 WSL 里跑：

```bash
cd <仓库根目录>
./bin/controller-gen-v0.22.0 object:headerFile=hack/boilerplate.go.txt,year=2026 paths=./...
./bin/controller-gen-v0.22.0 rbac:roleName=manager-role crd webhook paths=./... \
  output:crd:artifacts:config=config/crd/bases output:rbac:artifacts:config=config/rbac
```

### 4. PowerShell 改文件会毁掉中文
`Set-Content` / `-replace` 在 PowerShell 5.1 下按 ANSI 读写，会把中文字符串写成乱码。
改源码一律用编辑工具，不要用 shell 做文本替换。

## Critical Rules

### Never Edit These (Auto-Generated)
- `config/crd/bases/*.yaml` - from `controller-gen crd`
- `config/rbac/role.yaml` - from `controller-gen rbac`
- `config/webhook/manifests.yaml` - from `controller-gen webhook`
- `**/zz_generated.*.go` - from `controller-gen object`
- `PROJECT` - from `kubebuilder [OPTIONS]`

### Keep Project Structure
不要移动 `cmd/`、`api/`、`internal/`、`config/` 的位置，kubebuilder 与生成命令都依赖它们。

### E2E 需要在专用集群跑
本仓库不包含集群级 e2e，也没有 e2e 代码目录。真实 GPU、真实推理引擎和准入链路要在专用集群验证，
不要拿生产集群做破坏性测试；本地复跑用的清单和假模型不进仓库。

## After Making Changes

编辑 `*_types.go` 或 marker 后：重新生成 deepcopy 与 CRD/RBAC（见上面的 controller-gen 命令）。
编辑 `*.go` 后：`gofmt -w`，然后在 WSL 里跑 `go test ./...`。

## Testing & Development

```bash
go build ./...                    # Windows 可直接跑
pwsh -File .\hack\ps1\test.ps1    # WSL 里跑全部测试（含 envtest）
```

测试构成：

- `internal/controller/decide_test.go`：表驱动覆盖决策全部分支（离线、纯函数）；
- `internal/identity`、`internal/traffic`、`internal/workload`、`internal/accept`、`internal/webhook/v1alpha1`：各自的单元测试；
- `internal/controller/controller_envtest_test.go`：envtest 冒烟（受理 → 创建 Service/Deployment → 归属阻断）。

## 日志风格

遵循 Kubernetes 日志约定：首字母大写、结尾不加句号、过去式、指明对象类型。例如：

```go
log.Info("Created Deployment", "name", deployment.Name)
log.Error(err, "Failed to create Deployment", "name", deployment.Name)
```
