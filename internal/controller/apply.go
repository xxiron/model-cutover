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
	"context"
	"errors"
	"fmt"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/xxiron/model-cutover/api/v1alpha1"
	"github.com/xxiron/model-cutover/internal/traffic"
	"github.com/xxiron/model-cutover/internal/workload"
)

// Applier 执行 Decision 产出的单个资源动作（三步循环中的 Apply）。
//
// 它只做三件事：校验前置条件、执行幂等操作、把执行中得到的事实补回 status。
// 任何跨对象的顺序问题都交给下一轮 Observe 重新判断。
type Applier struct {
	Workloads *workload.Manager
	Traffic   *traffic.Manager
}

// Apply 执行一个动作。返回错误时调用方按现场写 Blocked，不继续推进业务。
func (a *Applier) Apply(ctx context.Context, cr *v1alpha1.ModelCutover, decision *Decision) error {
	if !decision.Action.Kind.RequiresResource() {
		// 只写 status 的动作：记录已经在 Decide 里算好，由 StatusStore 落盘。
		return nil
	}

	switch decision.Action.Kind {
	case ActionCreateDeployment:
		return a.createDeployment(ctx, cr, decision.Action)
	case ActionScaleDeployment:
		return a.scaleDeployment(ctx, cr, decision.Action)
	case ActionDeleteDeployment:
		return a.deleteDeployment(ctx, cr, decision.Action.Release)
	case ActionSwitchService:
		return a.switchService(ctx, cr, decision, decision.Action.Release)
	case ActionDetachService:
		return a.detachService(ctx, cr)
	default:
		return fmt.Errorf("apply: 未知动作 %q", decision.Action.Kind)
	}
}

// createDeployment 按冻结的目标创建 release Deployment。
func (a *Applier) createDeployment(
	ctx context.Context,
	cr *v1alpha1.ModelCutover,
	action Action,
) error {
	template, err := v1alpha1.PodTemplateSpecOf(action.Target.Template)
	if err != nil {
		return fmt.Errorf("apply: 解析目标模板失败: %w", err)
	}
	if template == nil {
		return errors.New("apply: 目标缺少模板，无法创建 Deployment")
	}

	// 稳定 Service 在第一个资源副作用里顺带创建：operation 已经先落盘，
	// 这里建 Service 与 Deployment 都属于同一次已持久化的操作。
	if _, err := a.Traffic.Ensure(ctx, cr); err != nil {
		return err
	}

	_, err = a.Workloads.Ensure(ctx, workload.Request{
		CRName:         cr.Name,
		Namespace:      cr.Namespace,
		OwnerUID:       cr.UID,
		OperationID:    action.OperationID,
		Release:        action.Target.Release,
		RevisionDigest: action.Target.Revision,
		TemplateHash:   action.Target.TemplateHash,
		Replicas:       action.Replicas,
		PodTemplate:    template,
	})
	return err
}

// scaleDeployment 把某个 release 的副本数设为目标值。
func (a *Applier) scaleDeployment(
	ctx context.Context,
	cr *v1alpha1.ModelCutover,
	action Action,
) error {
	deployment, err := a.Workloads.Get(ctx, cr.Namespace, cr.Name, action.Release)
	if err != nil {
		return err
	}
	if deployment == nil {
		// 对象已经不在了：目标副本数为 0 时这就是期望现场，其它情况让下一轮重新观察。
		return nil
	}
	return a.Workloads.Scale(ctx, deployment, action.Replicas)
}

// deleteDeployment 删除一个已归零的旧 Deployment。
func (a *Applier) deleteDeployment(ctx context.Context, cr *v1alpha1.ModelCutover, release string) error {
	deployment, err := a.Workloads.Get(ctx, cr.Namespace, cr.Name, release)
	if err != nil {
		return err
	}
	return a.Workloads.Delete(ctx, deployment)
}

// switchService 把稳定入口切到目标 release，并记录切换时刻。
func (a *Applier) switchService(
	ctx context.Context,
	cr *v1alpha1.ModelCutover,
	decision *Decision,
	release string,
) error {
	operation := decision.Status.Operation
	if operation == nil {
		return errors.New("apply: 没有进行中的操作，不能切流")
	}

	// Service 可能被外部删除过：切流前先确保它存在，再改 selector。
	if _, err := a.Traffic.Ensure(ctx, cr); err != nil {
		return err
	}

	switchedAt, err := a.Traffic.SwitchTo(ctx, cr, release, persistedSwitchTime(operation, release))
	if err != nil {
		return err
	}
	recordSwitchTime(&decision.Status, release, switchedAt)
	return nil
}

// detachService 把稳定入口撤到保留 selector。
func (a *Applier) detachService(ctx context.Context, cr *v1alpha1.ModelCutover) error {
	if _, err := a.Traffic.Ensure(ctx, cr); err != nil {
		return err
	}
	return a.Traffic.Detach(ctx, cr)
}

// persistedSwitchTime 返回已经持久化的切换时刻，用于保证幂等。
func persistedSwitchTime(operation *v1alpha1.OperationRecord, release string) *metav1.Time {
	if operation.Target.Release == release {
		return operation.SwitchedAt
	}
	if operation.Recovery != nil {
		return operation.Recovery.SwitchedBackAt
	}
	return nil
}

// recordSwitchTime 把切换时刻写回对应的记录。
func recordSwitchTime(status *v1alpha1.ModelCutoverStatus, release string, switchedAt time.Time) {
	operation := status.Operation
	if operation == nil {
		return
	}
	switch {
	case operation.Target.Release == release:
		updated := *operation
		updated.SwitchedAt = timePtr(switchedAt)
		status.Operation = &updated
	case operation.Recovery != nil:
		updatedOperation := *operation
		updatedRecovery := *operation.Recovery
		updatedRecovery.SwitchedBackAt = timePtr(switchedAt)
		updatedOperation.Recovery = &updatedRecovery
		status.Operation = &updatedOperation
	}
}
