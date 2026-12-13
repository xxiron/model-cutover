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

package controller

import (
	"errors"
	"fmt"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/xxiron/model-cutover/api/v1alpha1"
	"github.com/xxiron/model-cutover/internal/traffic"
	"github.com/xxiron/model-cutover/internal/workload"
)

// 本文件是展示层：把决策结果投影成 phase、reason、conditions 与阻断状态。
//
// 业务分支不直接拼 condition 字符串，展示层也不反过来决定业务；
// 两边唯一的交界是「决策产出的 status」。

// setPhaseForResult 按业务结果设置展示阶段。
//
// 只有 Succeeded 与 RolledBack 代表「业务目标已经就位」；Failed 表示恢复没有完成，
// 即便 stable 还存在，期望内容与现场也不一致，按 Blocked 展示。
func setPhaseForResult(status *v1alpha1.ModelCutoverStatus, result v1alpha1.OperationResult) {
	switch result {
	case v1alpha1.ResultSucceeded:
		status.Phase = v1alpha1.PhaseReady
		status.Reason = v1alpha1.ReasonCleanupDone
	case v1alpha1.ResultRolledBack:
		status.Phase = v1alpha1.PhaseReady
		status.Reason = v1alpha1.ReasonRecoverySucceeded
	default:
		status.Phase = v1alpha1.PhaseBlocked
		status.Reason = v1alpha1.ReasonRolloutFailed
	}
}

// blockedStatusForApplyError 在资源动作失败时给出可展示的状态。
//
// 业务结果不改写：资源动作失败只说明这一轮没做成，操作仍然在进行中，
// 但要把原因报告出来，避免现场看起来「什么都没发生」。
func blockedStatusForApplyError(snapshot Snapshot, err error) v1alpha1.ModelCutoverStatus {
	status := *snapshot.CR.Status.DeepCopy()
	status.ObservedGeneration = snapshot.CR.Generation
	status.LastReconcileAt = timePtr(snapshot.Now)
	status.Phase = v1alpha1.PhaseBlocked
	status.Reason = blockedReasonOf(status.Operation, err)
	setConditions(&status, snapshot)
	return status
}

// finishWithResidue 按收尾豁免结束操作。
//
// 仅当目标 Deployment 已经零副本且没有 Pod、只差删除动作本身时使用：
// 把有界残留摘要记进 lastAttempt，清除 operation，允许受理下一个目标，
// 不再为残留对象保留后台清理队列。
func finishWithResidue(
	snapshot Snapshot,
	release string,
	cause error,
) v1alpha1.ModelCutoverStatus {
	status := *snapshot.CR.Status.DeepCopy()
	status.ObservedGeneration = snapshot.CR.Generation
	status.LastReconcileAt = timePtr(snapshot.Now)

	result := v1alpha1.ResultFailed
	if status.Operation != nil {
		result = status.Operation.Result
	}

	residue := fmt.Sprintf("release %s 的 Deployment 删除受阻：%v", release, cause)
	if status.LastAttempt != nil {
		attempt := *status.LastAttempt
		attempt.Residue = residue
		status.LastAttempt = &attempt
	}
	status.Operation = nil

	setPhaseForResult(&status, result)
	setConditions(&status, snapshot)
	setCondition(&status, v1alpha1.ConditionCleanupBlocked, true, v1alpha1.ReasonCleanupBlocked, residue)
	return status
}

// blockedReasonOf 把资源动作错误映射成展示原因。
func blockedReasonOf(operation *v1alpha1.OperationRecord, err error) string {
	switch {
	case errors.Is(err, workload.ErrOwnershipConflict), errors.Is(err, traffic.ErrServiceConflict):
		return v1alpha1.ReasonOwnershipDrift
	case errors.Is(err, workload.ErrContentDrift):
		return v1alpha1.ReasonContentDrift
	case operation != nil && operation.Result != "":
		return v1alpha1.ReasonCleanupBlocked
	case operation != nil && operation.Recovering():
		return v1alpha1.ReasonRecoveryBlocked
	default:
		return v1alpha1.ReasonInvalidConfiguration
	}
}

// setConditions 生成四条展示条件。
func setConditions(status *v1alpha1.ModelCutoverStatus, snapshot Snapshot) {
	available := snapshot.ServiceRelease != "" &&
		snapshot.Endpoints.TargetEndpoints > 0 &&
		snapshot.Endpoints.ForeignEndpoints == 0
	setCondition(status, v1alpha1.ConditionAvailable, available,
		reasonIf(available, "EndpointsReady", "EndpointsNotReady"),
		messageIf(available, "稳定入口当前有可接流的端点", "稳定入口当前没有可接流的端点"))

	rolloutStatus := metav1.ConditionUnknown
	rolloutReason := "NoAttempt"
	if status.LastAttempt != nil && status.LastAttempt.Result != "" {
		rolloutReason = string(status.LastAttempt.Result)
		rolloutStatus = metav1.ConditionFalse
		if status.LastAttempt.Result == v1alpha1.ResultSucceeded {
			rolloutStatus = metav1.ConditionTrue
		}
	}
	setConditionStatus(status, v1alpha1.ConditionRolloutSucceeded, rolloutStatus,
		rolloutReason, "最近一次发布的业务结果")

	recoveryBlocked := status.Reason == v1alpha1.ReasonRecoveryBlocked ||
		status.Reason == v1alpha1.ReasonRecoveryTimedOut
	setCondition(status, v1alpha1.ConditionRecoveryBlocked, recoveryBlocked,
		reasonIf(recoveryBlocked, status.Reason, "RecoveryNotBlocked"),
		messageIf(recoveryBlocked, "自动恢复未能完成，需要人工处理", "自动恢复没有受阻"))

	cleanupBlocked := status.Operation != nil && status.Operation.CleanupBlocked
	setCondition(status, v1alpha1.ConditionCleanupBlocked, cleanupBlocked,
		reasonIf(cleanupBlocked, v1alpha1.ReasonCleanupBlocked, "CleanupNotBlocked"),
		messageIf(cleanupBlocked, "残留资源清理已到期，控制器不再主动重试", "没有受阻的清理"))
}

// setCondition 写入一条布尔条件，状态变化时才更新 LastTransitionTime。
func setCondition(
	status *v1alpha1.ModelCutoverStatus,
	conditionType string,
	ok bool,
	reason, message string,
) {
	conditionStatus := metav1.ConditionFalse
	if ok {
		conditionStatus = metav1.ConditionTrue
	}
	setConditionStatus(status, conditionType, conditionStatus, reason, message)
}

// setConditionStatus 写入一条三态条件。
func setConditionStatus(
	status *v1alpha1.ModelCutoverStatus,
	conditionType string,
	conditionStatus metav1.ConditionStatus,
	reason, message string,
) {
	meta.SetStatusCondition(&status.Conditions, metav1.Condition{
		Type:               conditionType,
		Status:             conditionStatus,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: status.ObservedGeneration,
	})
}

// reasonIf 按条件值返回两个 reason 之一。
func reasonIf(ok bool, trueReason, falseReason string) string {
	if ok {
		return trueReason
	}
	return falseReason
}

// messageIf 按条件值返回两条消息之一。
func messageIf(ok bool, trueMessage, falseMessage string) string {
	if ok {
		return trueMessage
	}
	return falseMessage
}
