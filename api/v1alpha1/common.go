/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package v1alpha1

// 本文件的取值集合是闭集，定义见 docs/design.md，不许在业务代码里自造：
//   Phase / Reason / Condition  -> 展示层与可观测性
//   Label / Annotation          -> 对象归属与四类标识
//   Default*                    -> 最小配置默认值（CRD schema default 的唯一来源）

// Phase 是展示用阶段，只由展示函数生成，不用来驱动业务分支。
type Phase string

const (
	// PhaseUpdating 表示有一次发布正在进行。
	PhaseUpdating Phase = "Updating"
	// PhaseRecovering 表示发布已失败，正在按固定基线做一次有界恢复。
	PhaseRecovering Phase = "Recovering"
	// PhaseReady 表示没有进行中的操作，稳定版本与期望内容一致。
	PhaseReady Phase = "Ready"
	// PhaseBlocked 表示现场不满足继续操作的条件（归属漂移、失败内容阻断、恢复或清理受阻）。
	PhaseBlocked Phase = "Blocked"
)

// UpdateStrategy 是本次更新方式。
type UpdateStrategy string

const (
	// UpdateStrategySurge 保留完整旧版，候选全部通过验收后切流（默认）。
	UpdateStrategySurge UpdateStrategy = "Surge"
	// UpdateStrategyScaleInFirst 先停旧再起新，用户显式接受停机。
	UpdateStrategyScaleInFirst UpdateStrategy = "ScaleInFirst"
)

// GPUMode 是 GPU 资源模式。实际请求量仍放在模板里。
type GPUMode string

const (
	// GPUModeExclusive 独占整卡。
	GPUModeExclusive GPUMode = "Exclusive"
	// GPUModeMIG 使用外部配置好的 MIG 分区。
	GPUModeMIG GPUMode = "MIG"
	// GPUModeShared 使用外部共享后端（含 time-slicing）。
	GPUModeShared GPUMode = "Shared"
)

// OperationResult 是一次操作的最终结果，只有这三种取值。
type OperationResult string

const (
	// ResultSucceeded 表示新版已提交为 stable。
	ResultSucceeded OperationResult = "Succeeded"
	// ResultRolledBack 表示失败目标已完整恢复基线。
	ResultRolledBack OperationResult = "RolledBack"
	// ResultFailed 表示无基线或恢复未完成。
	ResultFailed OperationResult = "Failed"
)

// Reason 是阶段原因与 Event reason 的闭集。
const (
	ReasonFirstDeploy          = "FirstDeploy"
	ReasonAccepted             = "Accepted"
	ReasonCandidateCreated     = "CandidateCreated"
	ReasonWaitingForCandidate  = "WaitingForCandidate"
	ReasonStoppingBaseline     = "StoppingBaseline"
	ReasonWaitingForAcceptance = "WaitingForAcceptance"
	ReasonAcceptanceFailed     = "AcceptanceFailed"
	ReasonServiceSwitched      = "ServiceSwitched"
	ReasonWaitingForEndpoints  = "WaitingForEndpoints"
	ReasonCommitted            = "Committed"
	ReasonRolloutTimedOut      = "RolloutTimedOut"
	ReasonRecoveryStarted      = "RecoveryStarted"
	ReasonRecoverySucceeded    = "RecoverySucceeded"
	ReasonRecoveryBlocked      = "RecoveryBlocked"
	ReasonRecoveryTimedOut     = "RecoveryTimedOut"
	ReasonRolloutFailed        = "RolloutFailed"
	ReasonNoBaseline           = "NoBaseline"
	ReasonRetryBlocked         = "RetryBlocked"
	ReasonCleanupDone          = "CleanupDone"
	ReasonCleanupBlocked       = "CleanupBlocked"
	ReasonResidualResources    = "ResidualResources"
	ReasonOwnershipDrift       = "OwnershipDrift"
	ReasonContentDrift         = "ContentDrift"
	ReasonReplicasAligned      = "ReplicasAligned"
	ReasonUpToDate             = "UpToDate"
	ReasonReplicasPending      = "ReplicasPending"
	ReasonInvalidConfiguration = "InvalidConfiguration"

	// Condition 专用原因。
	ReasonEndpointsReady     = "EndpointsReady"
	ReasonEndpointsNotReady  = "EndpointsNotReady"
	ReasonNoAttempt          = "NoAttempt"
	ReasonRecoveryNotBlocked = "RecoveryNotBlocked"
	ReasonCleanupNotBlocked  = "CleanupNotBlocked"
)

// Condition 类型闭集，分别展示入口可用性、发布结果、恢复受阻和残留资源。
const (
	// ConditionAvailable 表示稳定入口当前有可接流的端点。
	ConditionAvailable = "Available"
	// ConditionRolloutSucceeded 表示最近一次发布的结果。
	ConditionRolloutSucceeded = "RolloutSucceeded"
	// ConditionRecoveryBlocked 表示恢复受阻。
	ConditionRecoveryBlocked = "RecoveryBlocked"
	// ConditionCleanupBlocked 表示残留资源清理受阻。
	ConditionCleanupBlocked = "CleanupBlocked"
)

// 标签与注解常量。revision 短哈希只用于展示，
// 相等性判断一律比完整 digest 或 release。
const (
	LabelName     = "model-cutover/name"
	LabelRevision = "model-cutover/revision"
	LabelRelease  = "model-cutover/release"

	AnnotationRevisionDigest = "model-cutover/revision-digest"
	AnnotationTemplateHash   = "model-cutover/template-hash"
	AnnotationOperationID    = "model-cutover/operation-id"
	// AnnotationRuntimeConfig 与 AnnotationGPUConfig 是规范化模板元数据：
	// runtime、认证引用、GPU 模式与后端都进模板哈希，因此改它们会产生新的 release。
	AnnotationRuntimeConfig = "model-cutover/runtime-config"
	AnnotationGPUConfig     = "model-cutover/gpu-config"
)

// ServingPortName 是模板与 Service 共用的命名端口。
//
// Service 的 targetPort 固定写这个名称而不是数字：各版本运行端口可以不同，
// 稳定地址不随端口变化，命名端口是唯一能把两者解耦的写法。
const ServingPortName = "http"

// ReleaseSelector 返回选中某个 release 的标签选择器。
//
// Service 的 selector 与 Deployment 的 pod 选择器必须完全一致，否则「切流」之后
// 端点会落空；放在 API 包里就是为了两边只有一份定义。
func ReleaseSelector(crName, release string) map[string]string {
	return map[string]string{
		LabelName:    crName,
		LabelRelease: release,
	}
}

// ResourceNvidiaGPU 是整卡与 MIG 使用的扩展资源名。
const ResourceNvidiaGPU = "nvidia.com/gpu"

// 协议取值。运行时只支持 OpenAI 兼容。
const (
	ProtocolOpenAI = "openai"
	// AuthTokenKey 是 authSecretRef 指向的 Secret 里承载 token 的键。
	AuthTokenKey = "token"
)

// 推理路径只允许这两个，webhook 与验收共用。
const (
	InferencePathChatCompletions = "/v1/chat/completions"
	InferencePathCompletions     = "/v1/completions"
)

// 默认值常量。CRD schema 的 default 指向这些常量。
const (
	DefaultReplicas           int32 = 1
	DefaultServicePort        int32 = 8000
	DefaultRuntimePort        int32 = 8000
	DefaultRolloutSeconds     int32 = 1800
	DefaultRecoverySeconds    int32 = 900
	DefaultCleanupSeconds     int32 = 300
	DefaultPropagationSeconds int32 = 10
)
