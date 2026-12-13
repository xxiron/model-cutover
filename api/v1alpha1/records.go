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

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// 本文件定义三组持久化记录：stable、operation、lastAttempt。
//
// 三组记录只保存「现场无法推导的事实」：
//   - 谁是目前稳定的版本，以及它当时的完整配置；
//   - 这次操作冻结了什么目标、基线、规模、策略、期限，以及恢复和清理进行到哪一步；
//   - 上一次受理的内容指纹、已消费的重试标识和结果。
//
// 不保存「创建中、预热中、缩容中」这类执行阶段：它们都能从 Deployment、Pod、
// Service 的现场推导出来，写进 status 只会多一份会过期的副本。

// TargetRecord 冻结一次操作的目标身份。
//
// 发布期间修改 spec 不改变已经冻结的目标，所以目标必须是完整快照，不能只存 release。
type TargetRecord struct {
	// Revision 是权重 digest 的完整值。
	Revision string `json:"revision"`

	// Release 是部署单元短哈希，由 digest 与 template-hash 生成。
	Release string `json:"release"`

	// TemplateHash 是有效运行模板的完整 SHA-256。
	TemplateHash string `json:"templateHash"`

	// Template 是有效运行模板（已注入受管标签/注解后的 RawExtension）。
	// +optional
	Template *runtime.RawExtension `json:"template,omitempty"`

	// Runtime 是目标版本的协议配置快照。
	// +optional
	Runtime RuntimeSnapshot `json:"runtime,omitzero"`

	// GPUMode 与 GPUResource 记录目标版本使用的 GPU 模式与资源名。
	// +optional
	GPUMode GPUMode `json:"gpuMode,omitempty"`
	// +optional
	GPUResource string `json:"gpuResource,omitempty"`

	// Fingerprint 是内容指纹，只用于比较「是不是同一份内容」。
	// +optional
	Fingerprint string `json:"fingerprint,omitempty"`
}

// StableRecord 是最近一次成功提交的完整快照。
//
// 恢复、扩容和同版副本对齐都读它，不读当时的 spec。
type StableRecord struct {
	// Target 是稳定版本的完整身份。
	Target TargetRecord `json:"target,omitzero"`

	// Replicas 是已确认的副本规模。同版规模收敛时只更新这一项。
	// +optional
	Replicas int32 `json:"replicas,omitempty"`

	// CommittedAt 是提交时刻。
	// +optional
	CommittedAt *metav1.Time `json:"committedAt,omitempty"`
}

// RecoveryRecord 是一次有界恢复的事实。
//
// 恢复起点一旦持久化就不随控制器重启刷新；恢复预算与发布预算独立。
type RecoveryRecord struct {
	// Reason 是锁定恢复的原因，恢复期间不因候选再次成功而撤销。
	Reason string `json:"reason,omitempty"`

	// StartedAt 是恢复起点。
	StartedAt *metav1.Time `json:"startedAt,omitempty"`

	// Deadline 是恢复期限。
	Deadline *metav1.Time `json:"deadline,omitempty"`

	// BaselineRelease 是要恢复到的基线 release。首次部署失败时为空。
	BaselineRelease string `json:"baselineRelease,omitempty"`

	// StopCandidate 表示为恢复需要停止候选（ScaleInFirst 授权下的冷重建分支）。
	StopCandidate bool `json:"stopCandidate,omitempty"`

	// SwitchedBackAt 是入口切回基线的时刻，传播延迟从它起算。
	// +optional
	SwitchedBackAt *metav1.Time `json:"switchedBackAt,omitempty"`
}

// OperationRecord 是一次进行中或待收尾的操作。
//
// 除了现场推导不出来的事实，它不保存执行阶段。
type OperationRecord struct {
	// ID 是一次操作的唯一短标识，用来核对资源归属与幂等。
	ID string `json:"id"`

	// Target 是冻结的目标。
	Target TargetRecord `json:"target,omitzero"`

	// Baseline 是受理时的稳定版本快照。首次部署为空。
	// +optional
	Baseline *StableRecord `json:"baseline,omitempty"`

	// Replicas 是冻结的目标规模。
	Replicas int32 `json:"replicas"`

	// Strategy 是冻结的更新方式。
	Strategy UpdateStrategy `json:"strategy"`

	// StartedAt 与 Deadline 是发布起点与期限。期限包含调度、启动、验收和切流。
	StartedAt *metav1.Time `json:"startedAt,omitempty"`
	Deadline  *metav1.Time `json:"deadline,omitempty"`

	// SwitchedAt 是入口切到目标的时刻，传播延迟从它起算。
	// +optional
	SwitchedAt *metav1.Time `json:"switchedAt,omitempty"`

	// Recovery 非空表示操作已锁定恢复。
	// +optional
	Recovery *RecoveryRecord `json:"recovery,omitempty"`

	// Result 非空表示结果已确定，只剩收尾。
	// +optional
	Result OperationResult `json:"result,omitempty"`

	// ResultReason 是结果原因。
	// +optional
	ResultReason string `json:"resultReason,omitempty"`

	// FinishedAt 是结果确定时刻。
	// +optional
	FinishedAt *metav1.Time `json:"finishedAt,omitempty"`

	// CleanupDeadline 是收尾预算的截止时刻，与业务结果独立。
	// +optional
	CleanupDeadline *metav1.Time `json:"cleanupDeadline,omitempty"`

	// CleanupBlocked 表示收尾预算已到期，控制器不再主动重试清理。
	// +optional
	CleanupBlocked bool `json:"cleanupBlocked,omitempty"`
}

// InFlight 返回操作是否还没有确定结果。
func (r *OperationRecord) InFlight() bool {
	return r != nil && r.Result == ""
}

// Recovering 返回操作是否已经锁定恢复。
func (r *OperationRecord) Recovering() bool {
	return r != nil && r.Recovery != nil && r.Result == ""
}

// AttemptRecord 是最近一次受理尝试的结果。
//
// 同一失败内容不自动重发：只有内容变化或新的重试标识才授权再试一次。
type AttemptRecord struct {
	// Fingerprint 是本次受理内容的指纹。
	Fingerprint string `json:"fingerprint"`

	// RetryToken 是受理时已消费的重试标识。
	// +optional
	RetryToken string `json:"retryToken,omitempty"`

	// Result 是本次尝试的结果。
	// +optional
	Result OperationResult `json:"result,omitempty"`

	// Reason 是失败或恢复受阻的原因。
	// +optional
	Reason string `json:"reason,omitempty"`

	// FinishedAt 是结果确定时刻。
	// +optional
	FinishedAt *metav1.Time `json:"finishedAt,omitempty"`

	// Residue 是有界残留摘要：清理受阻或资源释放未知时记在这里，
	// 而不是继续保留 operation 阻止后续发布。
	// +optional
	Residue string `json:"residue,omitempty"`
}
