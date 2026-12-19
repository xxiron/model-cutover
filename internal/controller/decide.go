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
	"fmt"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/xxiron/model-cutover/api/v1alpha1"
	"github.com/xxiron/model-cutover/internal/identity"
	"github.com/xxiron/model-cutover/internal/traffic"
	"github.com/xxiron/model-cutover/internal/workload"
)

// 轮询间隔是控制器的实现细节，不属于 CRD 契约。
const (
	// steadyRequeueInterval 是无操作时的轮询间隔。
	steadyRequeueInterval = 30 * time.Second
	// inFlightRequeueInterval 是操作进行中的轮询间隔。
	inFlightRequeueInterval = 5 * time.Second
)

// ActionKind 是决策产出的资源动作类型。
//
// 每轮最多一个动作：跨对象的操作没有事务，一轮只做一个有因果依赖的动作，
// 中途失败时下一次调谐能从现场重新判断。
type ActionKind string

const (
	// ActionNone 表示这一轮只写 status（或什么都不做）。
	ActionNone ActionKind = ""
	// ActionAcceptOperation 受理一次新操作：先持久化，再产生资源副作用。
	ActionAcceptOperation ActionKind = "AcceptOperation"
	// ActionCreateDeployment 创建目标 release 的 Deployment。
	ActionCreateDeployment ActionKind = "CreateDeployment"
	// ActionScaleDeployment 调整某个 release 的副本数。
	ActionScaleDeployment ActionKind = "ScaleDeployment"
	// ActionSwitchService 把稳定 Service 的 selector 切到目标 release。
	ActionSwitchService ActionKind = "SwitchService"
	// ActionDetachService 把稳定 Service 撤到保留 selector。
	ActionDetachService ActionKind = "DetachService"
	// ActionCommitStable 提交新版本为 stable。
	ActionCommitStable ActionKind = "CommitStable"
	// ActionBeginRecovery 锁定一次有界恢复（只写 status，先持久化再动作）。
	ActionBeginRecovery ActionKind = "BeginRecovery"
	// ActionFinishRecovery 结束恢复并记录结果。
	ActionFinishRecovery ActionKind = "FinishRecovery"
	// ActionRecordFailure 记录无基线或恢复受阻的失败结果。
	ActionRecordFailure ActionKind = "RecordFailure"
	// ActionFinishOperation 收尾完成，释放 operation。
	ActionFinishOperation ActionKind = "FinishOperation"
	// ActionUpdateStableReplicas 同版规模收敛后更新 stable 的已确认规模。
	ActionUpdateStableReplicas ActionKind = "UpdateStableReplicas"
	// ActionDeleteDeployment 删除已经归零且没有 Pod 的旧 Deployment。
	ActionDeleteDeployment ActionKind = "DeleteDeployment"
)

// RequiresResource 返回该动作是否会写集群资源。
//
// 只有这五类动作需要 Applier 介入；其余动作只改 status，由 StatusStore 落盘。
func (k ActionKind) RequiresResource() bool {
	switch k {
	case ActionCreateDeployment,
		ActionScaleDeployment,
		ActionDeleteDeployment,
		ActionSwitchService,
		ActionDetachService:
		return true
	default:
		return false
	}
}

// Action 是决策产出的单个资源动作。
//
// 约定：创建类动作读 Target（完整身份），按 release 定位的动作（扩缩容、切流、删除）
// 读 Release。两者不会同时被使用，分开是为了让调用点只依赖自己需要的那一份。
type Action struct {
	Kind ActionKind
	// Release 是动作涉及的 release；Scale/Delete/Switch 用它与目标记录定位对象。
	Release string
	// Replicas 是目标副本数。
	Replicas int32
	// Target 是创建 Deployment 时使用的完整目标身份。
	Target v1alpha1.TargetRecord
	// OperationID 写进新建对象的注解。
	OperationID string
}

// Decision 是一轮决策的完整产出。
type Decision struct {
	Action Action
	// Status 是目标 status，由 StatusStore 统一落盘。
	Status v1alpha1.ModelCutoverStatus
	// RequeueAfter 是下一次观察的间隔。
	RequeueAfter time.Duration
	// Events 是这一轮要发出的 Event。
	Events []Event
	// Explanation 只用于日志，不落盘。
	Explanation string
}

// Decide 是唯一的业务决策入口。
//
// 顺序是硬约束：
//  1. 现场有不可信问题时阻断危险动作；
//  2. 操作已有结果时做有界收尾；
//  3. 操作已锁定恢复时按固定基线收敛；
//  4. 有未终结操作时继续冻结目标；
//  5. 无操作时先核对残留与最近失败阻断，再受理最新内容。
//
// 它是纯函数：只读 snapshot 与其中的注入时钟。
func Decide(snapshot Snapshot) Decision {
	decision := Decision{Status: *snapshot.CR.Status.DeepCopy()}
	decision.Status.ObservedGeneration = snapshot.CR.Generation

	operation := decision.Status.Operation

	switch {
	case len(snapshot.Problems) > 0:
		return decideBlocked(decision, snapshot, snapshot.Problems[0])
	case operation != nil && operation.Result != "":
		return decideCleanup(decision, snapshot)
	case operation != nil && operation.Recovering():
		return decideRecovery(decision, snapshot)
	case operation != nil && operation.InFlight():
		return decideRollout(decision, snapshot)
	default:
		return decideIdle(decision, snapshot)
	}
}

// decideBlocked 在观测到归属漂移、内容漂移或配置错误时阻断危险动作。
func decideBlocked(decision Decision, snapshot Snapshot, problem Problem) Decision {
	decision = decision.blockedAt(problem.Reason, problem.Detail)
	decision.emitIfChanged(snapshot, problem.Reason, problem.Detail, true)
	return finish(decision, snapshot)
}

// decideCleanup 在结果已确定后清理不再承接业务的旧 Deployment。
func decideCleanup(decision Decision, snapshot Snapshot) Decision {
	operation := decision.Status.Operation
	if operation.CleanupDeadline == nil {
		updated := *operation
		updated.CleanupDeadline = timePtr(snapshot.Now.Add(snapshot.CR.Spec.TimeBudget.CleanupDuration()))
		decision.Status.Operation = &updated
		operation = &updated
	}

	if operation.CleanupBlocked {
		return finish(decision.blockedAt(v1alpha1.ReasonCleanupBlocked,
			"清理预算已到期，控制器不再主动重试"), snapshot)
	}
	if snapshot.Now.After(operation.CleanupDeadline.Time) {
		updated := *operation
		updated.CleanupBlocked = true
		decision.Status.Operation = &updated
		decision = decision.blockedAt(v1alpha1.ReasonCleanupBlocked,
			"清理预算到期，保留现场等待外部问题解除")
		decision.emitIfChanged(snapshot, v1alpha1.ReasonCleanupBlocked,
			"清理预算到期，停止主动清理重试", true)
		return finish(decision, snapshot)
	}

	residual := deploymentsExcept(snapshot.Deployments, businessReleaseOf(&decision.Status))
	if residualRelease, ok := releaseToScaleDown(residual); ok {
		return finish(decision.updatingWith(
			Action{Kind: ActionScaleDeployment, Release: residualRelease, Replicas: 0},
			v1alpha1.ReasonResidualResources,
			"cleanup: 把不再承接业务的 release "+residualRelease+" 归零",
		), snapshot)
	}
	if waitingRelease, ok := releaseWithRemainingPods(residual); ok {
		return finish(decision.updating(
			v1alpha1.ReasonResidualResources,
			"cleanup: 等待 release "+waitingRelease+" 的 Pod 退出",
		), snapshot)
	}
	if len(residual) > 0 {
		return finish(decision.updatingWith(
			Action{Kind: ActionDeleteDeployment, Release: residual[0].Release},
			v1alpha1.ReasonResidualResources,
			"cleanup: 删除已归零的 release "+residual[0].Release,
		), snapshot)
	}

	// 收尾完成：释放 operation，结果早已写在 lastAttempt 里。
	decision = decision.updating(v1alpha1.ReasonCleanupDone, "cleanup: 收尾完成，操作结果 "+string(operation.Result))
	decision.Action = Action{Kind: ActionFinishOperation}
	decision.Status.Operation = nil
	decision.RequeueAfter = steadyRequeueInterval
	setPhaseForResult(&decision.Status, operation.Result)
	return finish(decision, snapshot)
}

// decideRollout 推进一次进行中的发布。
func decideRollout(decision Decision, snapshot Snapshot) Decision {
	operation := decision.Status.Operation
	candidate := operation.Target

	// 发布期限到期：不是立刻判失败，而是锁定一次有界恢复。
	if operation.Deadline == nil || snapshot.Now.After(operation.Deadline.Time) {
		return beginRecovery(decision, snapshot, v1alpha1.ReasonRolloutTimedOut, "发布期限到期")
	}

	// Scale-in-First：先停旧，等旧 Pod 真正退出，再申请资源创建候选。
	if operation.Strategy == v1alpha1.UpdateStrategyScaleInFirst {
		if decided, done := stopBaselineFirst(decision, snapshot); done {
			return decided
		}
	}

	if _, exists := snapshot.deploymentFor(candidate.Release); !exists {
		decision = decision.updatingWith(
			Action{
				Kind:        ActionCreateDeployment,
				Release:     candidate.Release,
				Replicas:    operation.Replicas,
				Target:      candidate,
				OperationID: operation.ID,
			},
			v1alpha1.ReasonCandidateCreated,
			"rollout: 创建候选 release "+candidate.Release,
		)
		decision.emitIfChanged(snapshot, v1alpha1.ReasonCandidateCreated,
			"创建候选 Deployment "+workload.DeploymentName(snapshot.CR.Name, candidate.Release), false)
		return finish(decision, snapshot)
	}

	candidateView, _ := snapshot.deploymentFor(candidate.Release)
	if !candidateView.Ready() {
		return finish(decision.updating(v1alpha1.ReasonWaitingForCandidate,
			fmt.Sprintf("rollout: 等待候选就绪（%d/%d）", candidateView.ReadyReplicas, candidateView.Replicas)),
			snapshot)
	}

	// 真实生成验收：任何一条失败都进入恢复，不把「没测到」当成功。
	if len(snapshot.TargetAcceptance.Failures) > 0 {
		return beginRecovery(decision, snapshot, v1alpha1.ReasonAcceptanceFailed, "候选真实生成验收失败")
	}
	if !snapshot.TargetAcceptance.Complete {
		return finish(decision.updating(v1alpha1.ReasonWaitingForAcceptance,
			fmt.Sprintf("rollout: 等待验收（%d/%d 通过）",
				len(snapshot.TargetAcceptance.AcceptedPods), snapshot.TargetAcceptance.ReadyPods)),
			snapshot)
	}

	if operation.SwitchedAt == nil {
		decision = decision.updatingWith(
			Action{Kind: ActionSwitchService, Release: candidate.Release},
			v1alpha1.ReasonServiceSwitched,
			"rollout: 把稳定 Service 切到 release "+candidate.Release,
		)
		decision.emitIfChanged(snapshot, v1alpha1.ReasonServiceSwitched, "候选通过验收，切换稳定入口", false)
		return finish(decision, snapshot)
	}

	// 传播等待 + 端点确认。传播时间算在发布预算内。
	propagation := snapshot.CR.Spec.TimeBudget.PropagationDuration()
	if remaining := traffic.PropagationWait(operation.SwitchedAt, snapshot.Now, propagation); remaining > 0 {
		decision = decision.updating(v1alpha1.ReasonWaitingForEndpoints,
			fmt.Sprintf("rollout: 等待传播 %s", remaining.Truncate(time.Second)))
		decision.RequeueAfter = remaining + time.Second
		return finish(decision, snapshot)
	}
	if !endpointsConfirmed(snapshot, candidate.Release, operation.Replicas) {
		return finish(decision.updating(v1alpha1.ReasonWaitingForEndpoints,
			fmt.Sprintf("rollout: 等待端点收敛（目标 %d、非目标 %d）",
				snapshot.Endpoints.TargetEndpoints, snapshot.Endpoints.ForeignEndpoints)),
			snapshot)
	}

	// 提交：写 stable、结果与清理起点，然后再清理旧版。
	commitStable(&decision.Status, operation, snapshot)
	decision = decision.updatingWith(Action{Kind: ActionCommitStable},
		v1alpha1.ReasonCommitted, "rollout: 提交 release "+candidate.Release)
	decision.emitIfChanged(snapshot, v1alpha1.ReasonCommitted, "新版已提交为稳定版本", false)
	return finish(decision, snapshot)
}

// stopBaselineFirst 在 Scale-in-First 下把旧版归零并等待 Pod 退出。
//
// 返回 done=true 表示这一轮已经产生动作或需要等待，调用方直接返回。
func stopBaselineFirst(decision Decision, snapshot Snapshot) (Decision, bool) {
	targetRelease := decision.Status.Operation.Target.Release
	for _, view := range snapshot.Deployments {
		if view.Release == targetRelease {
			continue
		}
		if view.Replicas > 0 {
			return finish(decision.updatingWith(
				Action{Kind: ActionScaleDeployment, Release: view.Release, Replicas: 0},
				v1alpha1.ReasonStoppingBaseline,
				"scale-in-first: 停止旧 release "+view.Release,
			), snapshot), true
		}
		if len(view.Pods) > 0 {
			return finish(decision.updating(v1alpha1.ReasonStoppingBaseline,
				"scale-in-first: 等待旧 release "+view.Release+" 的 Pod 退出"), snapshot), true
		}
	}
	return decision, false
}

// decideRecovery 执行一次有界恢复。
func decideRecovery(decision Decision, snapshot Snapshot) Decision {
	operation := decision.Status.Operation
	recovery := operation.Recovery

	if recovery.Deadline == nil || snapshot.Now.After(recovery.Deadline.Time) {
		decision = recordFailure(decision, snapshot, operation, v1alpha1.ReasonRecoveryTimedOut,
			"恢复预算到期，停止自动恢复")
		decision = decision.blockedWith(Action{Kind: ActionRecordFailure},
			v1alpha1.ReasonRecoveryTimedOut, "recovery: 预算到期")
		decision.emitIfChanged(snapshot, v1alpha1.ReasonRecoveryTimedOut,
			"恢复预算到期，结束自动恢复", true)
		return finish(decision, snapshot)
	}

	if operation.Baseline == nil {
		return finishWithoutBaseline(decision, snapshot)
	}

	baseline := operation.Baseline
	baselineRelease := baseline.Target.Release
	baselineView, baselineExists := snapshot.deploymentFor(baselineRelease)
	baselineUsable := baselineExists && baselineView.Replicas > 0

	// 基线不可用：需要冷重建。Surge 没有停机授权，不能为了恢复去停仍在服务的候选。
	if !baselineUsable && operation.Strategy == v1alpha1.UpdateStrategySurge && !recovery.StopCandidate {
		decision = recordFailure(decision, snapshot, operation, v1alpha1.ReasonRecoveryBlocked,
			"基线已不可用，继续恢复需要停止仍在接流的候选；本次发布没有停机授权")
		decision = decision.blockedWith(Action{Kind: ActionRecordFailure},
			v1alpha1.ReasonRecoveryBlocked, "recovery blocked: 缺少停机授权")
		decision.emitIfChanged(snapshot, v1alpha1.ReasonRecoveryBlocked,
			"恢复受阻：基线不可用且本次发布没有停机授权", true)
		return finish(decision, snapshot)
	}

	// 已授权停止候选：先归零候选，等 Pod 退出后再重建基线。
	candidate := operation.Target
	if recovery.StopCandidate {
		if view, ok := snapshot.deploymentFor(candidate.Release); ok {
			if view.Replicas > 0 {
				return finish(decision.recoveringWith(
					Action{Kind: ActionScaleDeployment, Release: candidate.Release, Replicas: 0},
					"recovery: 停止候选以释放资源"), snapshot)
			}
			if len(view.Pods) > 0 {
				return finish(decision.recovering("recovery: 等待候选 Pod 退出"), snapshot)
			}
		}
	}

	// 按快照恢复基线规模：不存在就按旧模板重建，存在就扩回已确认规模。
	if !baselineExists {
		return finish(decision.recoveringWith(
			Action{
				Kind:        ActionCreateDeployment,
				Release:     baselineRelease,
				Replicas:    baselineReplicas(baseline),
				Target:      baseline.Target,
				OperationID: operation.ID,
			},
			"recovery: 按快照重建基线 release "+baselineRelease), snapshot)
	}
	if baselineView.Replicas != baselineReplicas(baseline) {
		return finish(decision.recoveringWith(
			Action{Kind: ActionScaleDeployment, Release: baselineRelease, Replicas: baselineReplicas(baseline)},
			fmt.Sprintf("recovery: 把基线 release %s 恢复到 %d 副本", baselineRelease, baselineReplicas(baseline))),
			snapshot)
	}
	if !baselineView.Ready() {
		return finish(decision.recovering(
			fmt.Sprintf("recovery: 等待基线就绪（%d/%d）", baselineView.ReadyReplicas, baselineView.Replicas)),
			snapshot)
	}

	// 恢复前重新核对基线的真实生成，不能只信原生 readiness。
	if len(snapshot.BaselineAcceptance.Failures) > 0 {
		decision = recordFailure(decision, snapshot, operation, v1alpha1.ReasonRecoveryBlocked,
			"基线真实生成验收失败，无法确认旧版可用")
		decision = decision.blockedWith(Action{Kind: ActionRecordFailure},
			v1alpha1.ReasonRecoveryBlocked, "recovery blocked: 基线验收失败")
		decision.emitIfChanged(snapshot, v1alpha1.ReasonRecoveryBlocked,
			"恢复受阻：基线真实生成验收失败", true)
		return finish(decision, snapshot)
	}
	if !snapshot.BaselineAcceptance.Complete {
		return finish(decision.recovering("recovery: 等待基线验收"), snapshot)
	}

	// 入口已经指向基线时补记切换时刻，不能直接判定成功：
	// 没有传播等待和端点确认的「已切回」只是 selector 上的字面相等。
	if snapshot.ServiceRelease == baselineRelease && recovery.SwitchedBackAt == nil {
		updatedRecovery := *recovery
		updatedRecovery.SwitchedBackAt = timePtr(snapshot.Now)
		updatedOperation := *operation
		updatedOperation.Recovery = &updatedRecovery
		decision.Status.Operation = &updatedOperation
		return finish(decision.recovering("recovery: 记录入口已切回基线的时刻"), snapshot)
	}
	if snapshot.ServiceRelease != baselineRelease {
		return finish(decision.recoveringWith(
			Action{Kind: ActionSwitchService, Release: baselineRelease},
			"recovery: 把稳定入口切回基线 "+baselineRelease), snapshot)
	}

	propagation := snapshot.CR.Spec.TimeBudget.PropagationDuration()
	if remaining := traffic.PropagationWait(recovery.SwitchedBackAt, snapshot.Now, propagation); remaining > 0 {
		decision = decision.recovering(fmt.Sprintf("recovery: 等待传播 %s", remaining.Truncate(time.Second)))
		decision.RequeueAfter = remaining + time.Second
		return finish(decision, snapshot)
	}
	if !endpointsConfirmed(snapshot, baselineRelease, baselineReplicas(baseline)) {
		return finish(decision.recovering("recovery: 等待基线端点收敛"), snapshot)
	}

	// 恢复成功：基线已承接入口，候选交给收尾阶段清理。
	recordResult(&decision.Status, operation, v1alpha1.ResultRolledBack,
		v1alpha1.ReasonRecoverySucceeded, snapshot.Now, snapshot.cleanupDeadline())
	decision = decision.updatingWith(Action{Kind: ActionFinishRecovery},
		v1alpha1.ReasonRecoverySucceeded, "recovery: 已恢复基线并切回入口")
	decision.emitIfChanged(snapshot, v1alpha1.ReasonRecoverySucceeded, "已恢复最近稳定版本", false)
	return finish(decision, snapshot)
}

// finishWithoutBaseline 处理首次部署失败：撤路由、停候选，然后记录失败。
func finishWithoutBaseline(decision Decision, snapshot Snapshot) Decision {
	operation := decision.Status.Operation
	candidate := operation.Target

	if view, ok := snapshot.deploymentFor(candidate.Release); ok {
		if view.Replicas > 0 {
			return finish(decision.recoveringWith(
				Action{Kind: ActionScaleDeployment, Release: candidate.Release, Replicas: 0},
				"recovery: 无条件归零失败的首次部署候选"), snapshot)
		}
		if len(view.Pods) > 0 {
			return finish(decision.recovering("recovery: 等待失败候选的 Pod 退出"), snapshot)
		}
	}

	// 没有可信目标时使用保留 selector，并确认撤路由，不能把失败候选留在入口上。
	if snapshot.ServiceRelease == candidate.Release {
		return finish(decision.recoveringWith(
			Action{Kind: ActionDetachService},
			"recovery: 撤销失败候选的入口路由"), snapshot)
	}

	decision = recordFailure(decision, snapshot, operation, v1alpha1.ReasonNoBaseline,
		"首次部署失败且没有可恢复的基线")
	decision = decision.blockedWith(Action{Kind: ActionRecordFailure},
		v1alpha1.ReasonNoBaseline, "recovery: 首次部署失败，无基线可恢复")
	decision.emitIfChanged(snapshot, v1alpha1.ReasonNoBaseline,
		"首次部署失败：没有基线，停止自动尝试", true)
	return finish(decision, snapshot)
}

// decideIdle 在没有进行中操作时决定受理、对齐副本或阻断。
func decideIdle(decision Decision, snapshot Snapshot) Decision {
	// 残留对象：不属于 stable 的 Deployment 必须清理干净再受理下一次发布。
	if residual := deploymentsExcept(snapshot.Deployments, businessReleaseOf(&decision.Status)); len(residual) > 0 {
		return cleanupResidual(decision, snapshot, residual)
	}

	// 最近失败的内容不自动重发：只有内容变化或新的重试标识才授权再试一次。
	if blocksRetry(decision.Status.LastAttempt, snapshot) {
		decision = decision.blockedAt(v1alpha1.ReasonRetryBlocked, "idle: 同一失败内容不再自动重发")
		decision.emitIfChanged(snapshot, v1alpha1.ReasonRetryBlocked,
			"同一内容上次发布失败；修改内容或更换 retryToken 后再试", true)
		return finish(decision, snapshot)
	}

	// 内容与 stable 相同：只对齐副本，不产生新 release。
	if decision.Status.Stable != nil &&
		decision.Status.Stable.Target.Fingerprint == snapshot.Target.Fingerprint {
		return alignReplicas(decision, snapshot)
	}

	// 受理新内容：先持久化操作，下一轮才创建资源。
	return acceptOperation(decision, snapshot)
}

// cleanupResidual 清理已经不属于 stable 的残留 Deployment。
func cleanupResidual(decision Decision, snapshot Snapshot, residual []DeploymentView) Decision {
	if release, ok := releaseToScaleDown(residual); ok {
		return finish(decision.updatingWith(
			Action{Kind: ActionScaleDeployment, Release: release, Replicas: 0},
			v1alpha1.ReasonResidualResources,
			"idle: 归零残留 release "+release), snapshot)
	}
	if release, ok := releaseWithRemainingPods(residual); ok {
		return finish(decision.updating(v1alpha1.ReasonResidualResources,
			"idle: 等待残留 release "+release+" 的 Pod 退出"), snapshot)
	}
	return finish(decision.updatingWith(
		Action{Kind: ActionDeleteDeployment, Release: residual[0].Release},
		v1alpha1.ReasonResidualResources,
		"idle: 删除残留 release "+residual[0].Release), snapshot)
}

// alignReplicas 在内容不变时对齐副本规模。
func alignReplicas(decision Decision, snapshot Snapshot) Decision {
	stable := decision.Status.Stable
	wanted := snapshot.CR.Spec.ReplicasOrDefault()

	view, exists := snapshot.deploymentFor(stable.Target.Release)
	if !exists {
		return finish(decision.updatingWith(
			Action{
				Kind:     ActionCreateDeployment,
				Release:  stable.Target.Release,
				Replicas: wanted,
				Target:   stable.Target,
			},
			v1alpha1.ReasonReplicasPending,
			"idle: 稳定版本的 Deployment 不存在，按快照重建"), snapshot)
	}
	if view.Replicas != wanted {
		return finish(decision.updatingWith(
			Action{Kind: ActionScaleDeployment, Release: stable.Target.Release, Replicas: wanted},
			v1alpha1.ReasonReplicasPending,
			fmt.Sprintf("idle: 把副本从 %d 调整到 %d", view.Replicas, wanted)), snapshot)
	}
	if view.ReadyReplicas < wanted {
		return finish(decision.updating(v1alpha1.ReasonReplicasPending,
			fmt.Sprintf("idle: 等待副本就绪（%d/%d）", view.ReadyReplicas, wanted)), snapshot)
	}
	if stable.Replicas != wanted {
		updated := *stable
		updated.Replicas = wanted
		decision.Status.Stable = &updated
		decision.Action = Action{Kind: ActionUpdateStableReplicas}
		decision.setPhase(v1alpha1.PhaseReady, v1alpha1.ReasonReplicasAligned)
		decision.Explanation = "idle: 同版规模收敛，更新 stable 已确认规模"
		decision.RequeueAfter = steadyRequeueInterval
		return finish(decision, snapshot)
	}

	decision.Action = Action{Kind: ActionNone}
	decision.setPhase(v1alpha1.PhaseReady, v1alpha1.ReasonUpToDate)
	decision.Explanation = "idle: 稳定版本与期望内容一致"
	decision.RequeueAfter = steadyRequeueInterval
	return finish(decision, snapshot)
}

// acceptOperation 受理一次新操作，写入 operation 与 lastAttempt。
func acceptOperation(decision Decision, snapshot Snapshot) Decision {
	now := snapshot.Now
	operationID, err := identity.NewOperationID()
	if err != nil {
		// 随机源不可用时退化为时间戳，宁可重复也不要让发布停摆。
		operationID = fmt.Sprintf("op-%d", now.UnixNano())
	}

	operation := &v1alpha1.OperationRecord{
		ID:        operationID,
		Target:    snapshot.Target,
		Baseline:  decision.Status.Stable.DeepCopy(),
		Replicas:  snapshot.CR.Spec.ReplicasOrDefault(),
		Strategy:  snapshot.CR.Spec.StrategyOrDefault(),
		StartedAt: timePtr(now),
		Deadline:  timePtr(now.Add(snapshot.CR.Spec.TimeBudget.RolloutDuration())),
	}
	decision.Status.Operation = operation
	decision.Status.LastAttempt = &v1alpha1.AttemptRecord{
		Fingerprint: snapshot.Target.Fingerprint,
		RetryToken:  snapshot.CR.Spec.RetryToken,
	}

	reason := v1alpha1.ReasonFirstDeploy
	message := "受理首次部署"
	if operation.Baseline != nil {
		reason = v1alpha1.ReasonAccepted
		message = "受理新版本发布，目标 release " + snapshot.Target.Release
	}
	decision.Action = Action{Kind: ActionAcceptOperation}
	decision.setPhase(v1alpha1.PhaseUpdating, v1alpha1.ReasonAccepted)
	decision.Explanation = "accept: " + message
	decision.RequeueAfter = inFlightRequeueInterval
	decision.emitIfChanged(snapshot, reason, message, false)
	return finish(decision, snapshot)
}

// beginRecovery 锁定一次有界恢复。
func beginRecovery(decision Decision, snapshot Snapshot, reason, detail string) Decision {
	operation := decision.Status.Operation
	baselineRelease := ""
	if operation.Baseline != nil {
		baselineRelease = operation.Baseline.Target.Release
	}
	recovery := &v1alpha1.RecoveryRecord{
		Reason:          reason,
		StartedAt:       timePtr(snapshot.Now),
		Deadline:        timePtr(snapshot.Now.Add(snapshot.CR.Spec.TimeBudget.RecoveryDuration())),
		BaselineRelease: baselineRelease,
		// Scale-in-First 已经获得停机授权，恢复时可以直接停候选做冷重建。
		StopCandidate: operation.Strategy == v1alpha1.UpdateStrategyScaleInFirst,
	}

	updated := *operation
	updated.Recovery = recovery
	decision.Status.Operation = &updated

	decision = decision.recoveringWith(Action{Kind: ActionBeginRecovery}, "begin recovery: "+detail)
	decision.emitIfChanged(snapshot, reason, "发布失败，开始一次有界恢复："+detail, true)
	return finish(decision, snapshot)
}

// commitStable 把目标写成 stable 并确定发布结果。
func commitStable(
	status *v1alpha1.ModelCutoverStatus,
	operation *v1alpha1.OperationRecord,
	snapshot Snapshot,
) {
	status.Stable = &v1alpha1.StableRecord{
		Target:      operation.Target,
		Replicas:    operation.Replicas,
		CommittedAt: timePtr(snapshot.Now),
	}
	recordResult(status, operation, v1alpha1.ResultSucceeded, v1alpha1.ReasonCommitted,
		snapshot.Now, snapshot.cleanupDeadline())
}

// recordResult 确定一次操作的业务结果，并设置收尾预算起点。
func recordResult(
	status *v1alpha1.ModelCutoverStatus,
	operation *v1alpha1.OperationRecord,
	result v1alpha1.OperationResult,
	reason string,
	now time.Time,
	cleanupDeadline time.Time,
) {
	updated := *operation
	updated.Result = result
	updated.ResultReason = reason
	updated.FinishedAt = timePtr(now)
	updated.CleanupDeadline = timePtr(cleanupDeadline)
	status.Operation = &updated

	if status.LastAttempt != nil {
		attempt := *status.LastAttempt
		attempt.Result = result
		attempt.Reason = reason
		attempt.FinishedAt = timePtr(now)
		status.LastAttempt = &attempt
	}
}

// recordFailure 记录无法继续的失败结果，并把详细原因写进 lastAttempt。
func recordFailure(
	decision Decision,
	snapshot Snapshot,
	operation *v1alpha1.OperationRecord,
	reason, detail string,
) Decision {
	recordResult(&decision.Status, operation, v1alpha1.ResultFailed, reason,
		snapshot.Now, snapshot.cleanupDeadline())
	if decision.Status.LastAttempt != nil {
		attempt := *decision.Status.LastAttempt
		attempt.Reason = reason + ": " + detail
		decision.Status.LastAttempt = &attempt
	}
	return decision
}

// finish 补齐展示字段（阶段原因、条件、时间戳），并给默认重排间隔。
func finish(decision Decision, snapshot Snapshot) Decision {
	decision.Status.LastReconcileAt = timePtr(snapshot.Now)
	setConditions(&decision.Status, snapshot)
	if decision.RequeueAfter <= 0 {
		decision.RequeueAfter = steadyRequeueInterval
	}
	return decision
}

// 阶段与重排的组合辅助。它们让每个分支只表达「在等什么/要做什么」。

// updating 在 Updating 阶段等待。
func (d Decision) updating(reason, explanation string) Decision {
	d.Action = Action{Kind: ActionNone}
	d.setPhase(v1alpha1.PhaseUpdating, reason)
	d.Explanation = explanation
	d.RequeueAfter = inFlightRequeueInterval
	return d
}

// updatingWith 在 Updating 阶段执行一个动作。
func (d Decision) updatingWith(action Action, reason, explanation string) Decision {
	d = d.updating(reason, explanation)
	d.Action = action
	return d
}

// recovering 在 Recovering 阶段等待。
func (d Decision) recovering(explanation string) Decision {
	d.Action = Action{Kind: ActionNone}
	d.setPhase(v1alpha1.PhaseRecovering, v1alpha1.ReasonRecoveryStarted)
	d.Explanation = explanation
	d.RequeueAfter = inFlightRequeueInterval
	return d
}

// recoveringWith 在 Recovering 阶段执行一个动作。
func (d Decision) recoveringWith(action Action, explanation string) Decision {
	d = d.recovering(explanation)
	d.Action = action
	return d
}

// blockedAt 在 Blocked 阶段等待人工处理。
func (d Decision) blockedAt(reason, explanation string) Decision {
	d.Action = Action{Kind: ActionNone}
	d.setPhase(v1alpha1.PhaseBlocked, reason)
	d.Explanation = explanation
	d.RequeueAfter = steadyRequeueInterval
	return d
}

// blockedWith 在 Blocked 阶段记录一次终态动作（如写入失败结果）。
func (d Decision) blockedWith(action Action, reason, explanation string) Decision {
	d = d.blockedAt(reason, explanation)
	d.Action = action
	return d
}

// setPhase 写入展示阶段与原因。
func (d *Decision) setPhase(phase v1alpha1.Phase, reason string) {
	d.Status.Phase = phase
	d.Status.Reason = reason
}

// emitIfChanged 只在阶段或原因变化时发 Event，避免每轮刷屏。
func (d *Decision) emitIfChanged(snapshot Snapshot, reason, message string, warning bool) {
	if snapshot.CR.Status.Phase == d.Status.Phase && snapshot.CR.Status.Reason == reason {
		return
	}
	d.Events = append(d.Events, Event{Reason: reason, Message: message, Warning: warning})
}

// blocksRetry 判断最近一次失败是否仍然阻断同一内容。
func blocksRetry(attempt *v1alpha1.AttemptRecord, snapshot Snapshot) bool {
	if attempt == nil || attempt.Result == "" || attempt.Result == v1alpha1.ResultSucceeded {
		return false
	}
	return attempt.Fingerprint == snapshot.Target.Fingerprint &&
		attempt.RetryToken == snapshot.CR.Spec.RetryToken
}

// endpointsConfirmed 判断入口端点是否收敛到某个 release 的期望规模。
func endpointsConfirmed(snapshot Snapshot, release string, want int32) bool {
	return snapshot.ServiceRelease == release &&
		snapshot.Endpoints.ForeignEndpoints == 0 &&
		snapshot.Endpoints.TargetEndpoints == int(want)
}

// releaseToScaleDown 返回第一个还有副本、需要归零的 release。
func releaseToScaleDown(deployments []DeploymentView) (string, bool) {
	for _, view := range deployments {
		if view.Replicas > 0 {
			return view.Release, true
		}
	}
	return "", false
}

// releaseWithRemainingPods 返回第一个已归零但 Pod 还没退出的 release。
func releaseWithRemainingPods(deployments []DeploymentView) (string, bool) {
	for _, view := range deployments {
		if len(view.Pods) > 0 {
			return view.Release, true
		}
	}
	return "", false
}

// deploymentsExcept 返回 release 不在 keep 里的 Deployment。
func deploymentsExcept(deployments []DeploymentView, keep string) []DeploymentView {
	out := make([]DeploymentView, 0, len(deployments))
	for _, view := range deployments {
		if view.Release != keep {
			out = append(out, view)
		}
	}
	return out
}

// businessReleaseOf 返回当前应当承接业务的 release。
func businessReleaseOf(status *v1alpha1.ModelCutoverStatus) string {
	if status == nil || status.Stable == nil {
		return ""
	}
	return status.Stable.Target.Release
}

// baselineReplicas 返回基线快照里已确认的副本规模。
func baselineReplicas(baseline *v1alpha1.StableRecord) int32 {
	if baseline == nil || baseline.Replicas <= 0 {
		return v1alpha1.DefaultReplicas
	}
	return baseline.Replicas
}

// cleanupDeadline 返回新的收尾预算截止时刻。
func (s Snapshot) cleanupDeadline() time.Time {
	return s.Now.Add(s.CR.Spec.TimeBudget.CleanupDuration())
}

// timePtr 把时刻转成 metav1.Time 指针。
func timePtr(t time.Time) *metav1.Time {
	value := metav1.NewTime(t)
	return &value
}
