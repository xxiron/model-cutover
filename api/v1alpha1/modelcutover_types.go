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
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// ModelCutoverSpec 对应用户声明的期望状态。
//
// 字段分两类：
//   - 影响部署内容的（revision、template、runtime、gpu）：变化即进入发布路径；
//   - 只影响规模、方式、期限的（replicas、updateStrategy、timeBudget、retryToken）：
//     不产生新 release，也不改变内容指纹。
type ModelCutoverSpec struct {
	// Revision 是权重/模型的不可变内容摘要（digest），必填，不接受可漂移的 tag。
	// +required
	Revision string `json:"revision"`

	// Template 是 Pod 模板，必填。控制器只接管受管标签与注解，其余字段原样透传。
	//
	// 用 RawExtension 而不是 corev1.PodTemplateSpec：后者会让整个内置 PodSpec schema
	// 展开进 CRD（近 2MB）。必填字段与探针由 validating webhook 校验。
	// +required
	Template runtime.RawExtension `json:"template"`

	// Replicas 是本服务的副本数，至少 1。
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=1
	// +optional
	Replicas int32 `json:"replicas,omitempty"`

	// Runtime 是推理服务的协议层配置。
	// +optional
	Runtime RuntimeSpec `json:"runtime,omitzero"`

	// ServicePort 是稳定 Service 的对外端口，创建后不再改变。
	// 容器端口由 runtime.port 决定，两者通过命名端口 http 解耦。
	// +kubebuilder:default=8000
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +optional
	ServicePort int32 `json:"servicePort,omitempty"`

	// UpdateStrategy 是本次更新方式。默认 Surge：保留完整旧版，
	// 候选全部验收后切流。ScaleInFirst 表示用户显式接受更新与必要恢复中的停机。
	// +kubebuilder:validation:Enum=Surge;ScaleInFirst
	// +kubebuilder:default="Surge"
	// +optional
	UpdateStrategy UpdateStrategy `json:"updateStrategy,omitempty"`

	// GPU 声明资源模式与后端。实际资源申请量仍以模板为唯一来源。
	// +optional
	GPU GPUSpec `json:"gpu,omitzero"`

	// TimeBudget 是发布、恢复、清理三种时间预算，独立计量。
	// +optional
	TimeBudget TimeBudget `json:"timeBudget,omitzero"`

	// RetryToken 是重试标识：只改它不会改变内容指纹，但会授权同一内容再尝试一次。
	// 同一失败内容只在该标识变化后才重新受理。
	// +optional
	RetryToken string `json:"retryToken,omitempty"`
}

// GPUSpec 是 GPU 模式与后端声明。
type GPUSpec struct {
	// Mode 是资源模式：Exclusive（整卡）、MIG（外部配置的分区）、Shared（外部共享后端）。
	// +kubebuilder:validation:Enum=Exclusive;MIG;Shared
	// +kubebuilder:default="Exclusive"
	// +optional
	Mode GPUMode `json:"mode,omitempty"`

	// Backend 是提供资源的后端标识（设备插件或调度后端名），例如 nvidia-device-plugin、hami。
	// 留空表示按集群默认设备插件处理。
	// +optional
	Backend string `json:"backend,omitempty"`

	// AllowSharedRisk 表示显式接受共卡风险：仅对没有显存隔离的共享模式有意义，
	// 不等价于许可主动缩旧。
	// +optional
	AllowSharedRisk bool `json:"allowSharedRisk,omitempty"`
}

// ModeOrDefault 把空值折成默认模式。
func (g GPUSpec) ModeOrDefault() GPUMode {
	if g.Mode == "" {
		return GPUModeExclusive
	}
	return g.Mode
}

// TimeBudget 是三种独立预算。传播等待包含在发布预算内。
type TimeBudget struct {
	// RolloutSeconds 是发布总期限，包含调度、启动、验收和切流。
	// +kubebuilder:default=1800
	// +kubebuilder:validation:Minimum=1
	// +optional
	RolloutSeconds int32 `json:"rolloutSeconds,omitempty"`

	// RecoverySeconds 是恢复预算，从锁定恢复起算，与发布预算独立。
	// +kubebuilder:default=900
	// +kubebuilder:validation:Minimum=1
	// +optional
	RecoverySeconds int32 `json:"recoverySeconds,omitempty"`

	// CleanupSeconds 是收尾预算，从结果确定起算。
	// +kubebuilder:default=300
	// +kubebuilder:validation:Minimum=1
	// +optional
	CleanupSeconds int32 `json:"cleanupSeconds,omitempty"`

	// PropagationSeconds 是切流后等待 kube-proxy 传播的时间。
	// 使用指针以区分「未填写（走默认 10s）」与「显式设为 0（不等待）」。
	// +kubebuilder:default=10
	// +kubebuilder:validation:Minimum=0
	// +optional
	PropagationSeconds *int32 `json:"propagationSeconds,omitempty"`
}

// RolloutDuration 返回发布预算。
func (b TimeBudget) RolloutDuration() time.Duration {
	return time.Duration(secondsOrDefault(b.RolloutSeconds, DefaultRolloutSeconds)) * time.Second
}

// RecoveryDuration 返回恢复预算。
func (b TimeBudget) RecoveryDuration() time.Duration {
	return time.Duration(secondsOrDefault(b.RecoverySeconds, DefaultRecoverySeconds)) * time.Second
}

// CleanupDuration 返回收尾预算。
func (b TimeBudget) CleanupDuration() time.Duration {
	return time.Duration(secondsOrDefault(b.CleanupSeconds, DefaultCleanupSeconds)) * time.Second
}

// PropagationDuration 返回传播等待时长；未指定时走默认值，显式设为 0 时不等待。
func (b TimeBudget) PropagationDuration() time.Duration {
	if b.PropagationSeconds == nil {
		return time.Duration(DefaultPropagationSeconds) * time.Second
	}
	if *b.PropagationSeconds <= 0 {
		return 0
	}
	return time.Duration(*b.PropagationSeconds) * time.Second
}

// secondsOrDefault 把 0（含未填）折成默认值。
func secondsOrDefault(value, fallback int32) int32 {
	if value > 0 {
		return value
	}
	return fallback
}

// StrategyOrDefault 把空值折成默认更新方式。
func (s ModelCutoverSpec) StrategyOrDefault() UpdateStrategy {
	if s.UpdateStrategy == "" {
		return UpdateStrategySurge
	}
	return s.UpdateStrategy
}

// ReplicasOrDefault 返回至少 1 的副本数。
func (s ModelCutoverSpec) ReplicasOrDefault() int32 {
	if s.Replicas > 0 {
		return s.Replicas
	}
	return DefaultReplicas
}

// ServicePortOrDefault 返回稳定入口端口。
func (s ModelCutoverSpec) ServicePortOrDefault() int32 {
	if s.ServicePort > 0 {
		return s.ServicePort
	}
	return DefaultServicePort
}

// ModelCutoverStatus 是控制器上报的观测状态。
//
// 唯一写入口是 StatusStore；三组记录之外不保存执行阶段。
type ModelCutoverStatus struct {
	// Phase 是展示用阶段：Updating、Recovering、Ready、Blocked。
	// +optional
	Phase Phase `json:"phase,omitempty"`

	// Reason 是展示原因的闭集取值。
	// +optional
	Reason string `json:"reason,omitempty"`

	// ObservedGeneration 是已处理的 spec generation，只给 kubectl 看。
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Stable 是最近提交的完整快照。
	// +optional
	Stable *StableRecord `json:"stable,omitempty"`

	// Operation 是进行中或待收尾的操作。
	// +optional
	Operation *OperationRecord `json:"operation,omitempty"`

	// LastAttempt 是最近一次受理尝试的结果。
	// +optional
	LastAttempt *AttemptRecord `json:"lastAttempt,omitempty"`

	// Conditions 分别展示入口可用性、发布结果、恢复受阻和残留资源。
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// LastReconcileAt 是上一轮处理时刻，用于排查「控制器是否还在工作」。
	// +optional
	LastReconcileAt *metav1.Time `json:"lastReconcileAt,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=mc,scope=Namespaced
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Stable",type=string,JSONPath=`.status.stable.target.release`
// +kubebuilder:printcolumn:name="Strategy",type=string,JSONPath=`.spec.updateStrategy`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// ModelCutover 是 ModelCutover 的 Schema。
type ModelCutover struct {
	metav1.TypeMeta `json:",inline"`

	// metadata 是标准对象元数据。
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec 是用户声明的期望状态。
	// +required
	Spec ModelCutoverSpec `json:"spec"`

	// status 是控制器上报的观测状态，唯一写入口是 StatusStore。
	// +optional
	Status ModelCutoverStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// ModelCutoverList 包含一组 ModelCutover。
type ModelCutoverList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []ModelCutover `json:"items"`
}
