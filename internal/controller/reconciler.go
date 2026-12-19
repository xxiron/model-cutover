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
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/xxiron/model-cutover/api/v1alpha1"
	"github.com/xxiron/model-cutover/internal/accept"
	"github.com/xxiron/model-cutover/internal/auth"
	"github.com/xxiron/model-cutover/internal/clock"
	"github.com/xxiron/model-cutover/internal/traffic"
	"github.com/xxiron/model-cutover/internal/workload"
)

// applierRetryInterval 是资源动作失败后的重试间隔。
const applierRetryInterval = 5 * time.Second

// Reconciler 串联 Observe → Decide → Apply 三步调谐循环。
//
// 依赖全部通过接口或可替换实现注入：时钟用于测试、验收用于 envtest
// 与真实集群的切换。
type Reconciler struct {
	Status   *StatusStore
	Events   *EventRecorder
	Observer *Observer
	Applier  *Applier
	Metrics  *Metrics
}

// +kubebuilder:rbac:groups=modelcutover.model-cutover.io,resources=modelcutovers,verbs=get;list;watch
// +kubebuilder:rbac:groups=modelcutover.model-cutover.io,resources=modelcutovers/status,verbs=get;update;patch
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=apps,resources=replicasets,verbs=get
// +kubebuilder:rbac:groups=discovery.k8s.io,resources=endpointslices,verbs=get;list;watch
// +kubebuilder:rbac:groups=coordination.k8s.io,resources=leases,verbs=get;list;watch;create;update;patch;delete

// NewReconciler 组装生产实现。
func NewReconciler(mgr ctrl.Manager) *Reconciler {
	realClock := clock.Real{}
	workloadManager := &workload.Manager{Client: mgr.GetClient(), Reader: mgr.GetAPIReader()}
	trafficManager := &traffic.Manager{Client: mgr.GetClient(), Clock: realClock}
	tokenSource := &auth.FromSecret{Reader: mgr.GetAPIReader(), Clock: realClock}

	verifier := &accept.HTTPVerifier{
		Tokens: tokenSource,
		Clock:  realClock,
	}

	statusStore := &StatusStore{Client: mgr.GetClient(), Reader: mgr.GetAPIReader()}
	statusStore.OnWrite = observeStatusWrite

	return &Reconciler{
		Status:   statusStore,
		Events:   &EventRecorder{Recorder: mgr.GetEventRecorder("modelcutover")},
		Observer: NewObserver(mgr.GetClient(), workloadManager, trafficManager, verifier, realClock),
		Applier:  &Applier{Workloads: workloadManager, Traffic: trafficManager},
		Metrics:  &Metrics{},
	}
}

// Reconcile 是一轮调谐的入口。
//
// 出错也不返回 error 交给 controller-runtime 无限退避：业务失败要能被观测到、
// 也要保留定时重排，所以统一返回带 RequeueAfter 的结果。
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := logf.FromContext(ctx).WithValues("modelcutover", req.String())

	cr, err := r.Status.Get(ctx, req.NamespacedName)
	if err != nil {
		if client.IgnoreNotFound(err) == nil {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}
	// 删除交给 ownerReference 与 Kubernetes GC，本控制器不新增删除 finalizer。
	if cr.DeletionTimestamp != nil {
		return ctrl.Result{}, nil
	}

	snapshot, err := r.Observer.Observe(ctx, cr)
	if err != nil {
		logger.Error(err, "Failed to observe ModelCutover")
		r.Events.Emit(cr, Event{
			Reason:  v1alpha1.ReasonInvalidConfiguration,
			Message: "观察现场失败：" + err.Error(),
			Warning: true,
		})
		return ctrl.Result{RequeueAfter: applierRetryInterval}, nil
	}

	decision := Decide(snapshot)
	logger.V(1).Info("Decided reconcile action for ModelCutover",
		"action", string(decision.Action.Kind),
		"phase", string(decision.Status.Phase),
		"explanation", decision.Explanation)

	if err := r.Applier.Apply(ctx, cr, &decision); err != nil {
		return r.reportApplyError(ctx, cr, snapshot, decision, err)
	}

	for _, event := range decision.Events {
		r.Events.Emit(cr, event)
	}
	if err := r.Status.Apply(ctx, req.NamespacedName, decision.Status); err != nil {
		logger.Error(err, "Failed to update ModelCutover status")
		return ctrl.Result{}, err
	}
	r.Metrics.observe(snapshot, decision)

	return ctrl.Result{RequeueAfter: decision.RequeueAfter}, nil
}

// reportApplyError 把资源动作失败落到 status 并返回重试结果。
//
// 删除动作有一条例外：目标 Deployment 已经零副本且没有 Pod，只是删除调用本身失败时，
// 按收尾豁免结束操作，把残留摘要记进 lastAttempt，不保留一个永远删不掉的 operation。
func (r *Reconciler) reportApplyError(
	ctx context.Context,
	cr *v1alpha1.ModelCutover,
	snapshot Snapshot,
	decision Decision,
	applyErr error,
) (ctrl.Result, error) {
	logger := logf.FromContext(ctx).WithValues(
		"modelcutover", client.ObjectKeyFromObject(cr).String(),
		"action", string(decision.Action.Kind),
	)
	logger.Error(applyErr, "Failed to apply resource action for ModelCutover")

	status := blockedStatusForApplyError(snapshot, applyErr)
	if view, ok := snapshot.deploymentFor(decision.Action.Release); ok &&
		decision.Action.Kind == ActionDeleteDeployment &&
		view.Replicas == 0 && len(view.Pods) == 0 {
		status = finishWithResidue(snapshot, decision.Action.Release, applyErr)
	}

	r.Events.Emit(cr, Event{
		Reason:  status.Reason,
		Message: "执行资源动作失败：" + applyErr.Error(),
		Warning: true,
	})
	if statusErr := r.Status.Apply(ctx, client.ObjectKeyFromObject(cr), status); statusErr != nil {
		logger.Error(statusErr, "Failed to record blocked status for ModelCutover")
		return ctrl.Result{}, statusErr
	}
	return ctrl.Result{RequeueAfter: applierRetryInterval}, nil
}

// SetupWithManager 注册 controller 与事件源。
//
// Pod 经 ReplicaSet、Deployment 的 ownerReference 映射到 CR，不能用 Owns(Pod)：
// Pod 不是 CR 的直接子对象。
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.ModelCutover{}, builder.WithPredicates(modelCutoverPredicate{})).
		Named("modelcutover").
		WithOptions(controller.Options{MaxConcurrentReconciles: 1}).
		Owns(&appsv1.Deployment{}).
		Owns(&corev1.Service{}).
		Watches(&corev1.Pod{}, podToModelCutover()).
		Watches(&discoveryv1.EndpointSlice{}, endpointSliceToModelCutover()).
		Complete(r)
}
