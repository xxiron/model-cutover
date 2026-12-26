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
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/xxiron/model-cutover/api/v1alpha1"
	"github.com/xxiron/model-cutover/internal/accept"
	"github.com/xxiron/model-cutover/internal/clock"
	"github.com/xxiron/model-cutover/internal/identity"
	"github.com/xxiron/model-cutover/internal/ownerref"
	"github.com/xxiron/model-cutover/internal/traffic"
	"github.com/xxiron/model-cutover/internal/workload"
)

// Problem 是观测到的、必须阻断危险动作的现场问题。
type Problem struct {
	// Reason 是展示原因，取自 api/v1alpha1 的闭集。
	Reason string
	// Detail 是给人看的具体说明。
	Detail string
}

// DeploymentView 是一个受管 Deployment 的观察结果。
type DeploymentView struct {
	Release            string
	Generation         int64
	ObservedGeneration int64
	Replicas           int32
	ReadyReplicas      int32
	TemplateHash       string
	Pods               []workload.Pod
}

// Ready 返回该 release 是否已经达到期望规模的原生就绪。
func (v DeploymentView) Ready() bool {
	return v.ObservedGeneration >= v.Generation &&
		v.ReadyReplicas >= v.Replicas &&
		v.Replicas > 0
}

// AcceptanceReport 是一个 release 的真实生成验收结果。
type AcceptanceReport struct {
	// ReadyPods 是参与验收的就绪 Pod 数。
	ReadyPods int
	// AcceptedPods 是验收通过的 Pod UID 集合。
	AcceptedPods map[types.UID]struct{}
	// Failures 是判定失败的 Pod 及其分类。
	Failures map[types.UID]accept.Verdict
	// Complete 表示该 release 的全部就绪 Pod 都通过了验收。
	Complete bool
}

// Snapshot 是一轮决策所需的全部现场事实。
//
// Decide 只读它，不读集群、不读 HTTP、不读真实时间。
type Snapshot struct {
	Now time.Time
	CR  *v1alpha1.ModelCutover

	// Target 是期望内容的完整身份，由 Observe 一次算好。
	Target v1alpha1.TargetRecord

	// ServiceRelease 是入口当前指向的 release，空表示保留 selector。
	ServiceRelease string

	// Deployments 是本 CR 管理的全部 Deployment。
	Deployments []DeploymentView

	// TargetAcceptance 是目标 release 的验收结果。
	TargetAcceptance AcceptanceReport
	// BaselineAcceptance 是恢复基线的验收结果。
	BaselineAcceptance AcceptanceReport

	// Endpoints 是入口端点计数。
	Endpoints traffic.EndpointCounts

	// Problems 是阻断危险动作的现场问题。
	Problems []Problem
}

// deploymentFor 按 release 查找 Deployment 观察结果。
func (s Snapshot) deploymentFor(release string) (DeploymentView, bool) {
	return findDeployment(s.Deployments, release)
}

// Observer 负责把集群现场读成 Snapshot。
//
// 验收在这一层完成：它需要真实 HTTP 调用，而 Decide 必须是纯函数。
type Observer struct {
	Client    client.Client
	Workloads *workload.Manager
	Traffic   *traffic.Manager
	Verifier  accept.Verifier
	Clock     clock.Clock

	// evidence 是验收结论的内存缓存，绑定 Pod UID、容器 ID 与重启次数。
	evidence *acceptanceCache
}

// NewObserver 构造 Observer 并初始化验收缓存。
func NewObserver(
	apiClient client.Client,
	workloads *workload.Manager,
	trafficManager *traffic.Manager,
	verifier accept.Verifier,
	injectedClock clock.Clock,
) *Observer {
	return &Observer{
		Client:    apiClient,
		Workloads: workloads,
		Traffic:   trafficManager,
		Verifier:  verifier,
		Clock:     injectedClock,
		evidence:  newAcceptanceCache(),
	}
}

// Observe 读取一轮现场。
func (o *Observer) Observe(ctx context.Context, cr *v1alpha1.ModelCutover) (Snapshot, error) {
	snapshot := Snapshot{Now: o.Clock.Now(), CR: cr}

	template, releaseIdentity, err := identity.EffectiveTemplate(&cr.Spec)
	if err != nil {
		return snapshot, fmt.Errorf("observe: 计算有效模板失败: %w", err)
	}
	target, err := targetRecordOf(template, releaseIdentity, cr)
	if err != nil {
		return snapshot, err
	}
	snapshot.Target = target

	if err := v1alpha1.ValidateServingContract(template, cr.Spec.Runtime); err != nil {
		snapshot.Problems = append(snapshot.Problems, Problem{
			Reason: v1alpha1.ReasonInvalidConfiguration,
			Detail: err.Error(),
		})
	}

	service, serviceProblem, err := o.observeService(ctx, cr)
	if err != nil {
		return snapshot, err
	}
	snapshot.ServiceRelease = traffic.CurrentRelease(service)
	if serviceProblem != nil {
		snapshot.Problems = append(snapshot.Problems, *serviceProblem)
	}

	activeTarget := activeTargetOf(cr.Status.Operation, target)
	deployments, deploymentProblems, err := o.observeDeployments(ctx, cr, activeTarget.Release, activeTarget.TemplateHash)
	if err != nil {
		return snapshot, err
	}
	snapshot.Deployments = deployments
	snapshot.Problems = append(snapshot.Problems, deploymentProblems...)

	// 只在进行中的发布阶段验收冻结的候选目标；发布期间修改 spec 不会切换验收对象，
	// 稳态与收尾阶段也不再对线上副本重复发起生成探测。
	if cr.Status.Operation.InFlight() && !cr.Status.Operation.Recovering() {
		targetRuntime := targetRuntimeOf(cr.Status.Operation, cr.Spec.Runtime)
		snapshot.TargetAcceptance = o.acceptForRelease(ctx, cr, activeTarget.Release, deployments, targetRuntime)
	}
	if cr.Status.Operation.Recovering() {
		if baselineRelease := baselineReleaseOf(cr.Status.Operation); baselineRelease != "" {
			// 基线必须用快照里的旧配置验收：用户在被拒绝的发布期间改了 spec，
			// 用新值去验收旧版本会得出错误结论。
			baselineRuntime := baselineRuntimeOf(cr.Status.Operation, cr.Spec.Runtime)
			snapshot.BaselineAcceptance = o.acceptForRelease(ctx, cr, baselineRelease, deployments, baselineRuntime)
		}
	}

	endpoints, err := o.observeEndpoints(ctx, cr, service, deployments)
	if err != nil {
		return snapshot, err
	}
	snapshot.Endpoints = endpoints

	o.evidence.prune(cr.UID, deployments)
	return snapshot, nil
}

// observeService 读取稳定 Service 并核对归属与端口。
func (o *Observer) observeService(
	ctx context.Context,
	cr *v1alpha1.ModelCutover,
) (*corev1.Service, *Problem, error) {
	service := &corev1.Service{}
	err := o.Client.Get(ctx, types.NamespacedName{Namespace: cr.Namespace, Name: cr.Name}, service)
	if apierrors.IsNotFound(err) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("observe: 读取 Service 失败: %w", err)
	}

	switch err := traffic.Validate(service, cr); {
	case errors.Is(err, traffic.ErrServiceConflict):
		return service, &Problem{
			Reason: v1alpha1.ReasonOwnershipDrift,
			Detail: "同名 Service 存在但不归本 ModelCutover 管理",
		}, nil
	case errors.Is(err, traffic.ErrServicePortChanged):
		return service, &Problem{
			Reason: v1alpha1.ReasonInvalidConfiguration,
			Detail: err.Error() + "；端口创建后固定，需要重建 Service",
		}, nil
	case err != nil:
		return service, nil, err
	}
	return service, nil, nil
}

// observeDeployments 读取本 CR 管理的全部 Deployment 及其 Pod。
func (o *Observer) observeDeployments(
	ctx context.Context,
	cr *v1alpha1.ModelCutover,
	targetRelease string,
	targetTemplateHash string,
) ([]DeploymentView, []Problem, error) {
	items, err := o.Workloads.List(ctx, cr.Namespace, cr.Name)
	if err != nil {
		return nil, nil, err
	}

	views := make([]DeploymentView, 0, len(items))
	var problems []Problem
	for i := range items {
		deployment := &items[i]
		if !ownerref.ControlledBy(deployment.OwnerReferences, cr.UID) {
			problems = append(problems, Problem{
				Reason: v1alpha1.ReasonOwnershipDrift,
				Detail: fmt.Sprintf("Deployment %s 带受管标签但不归本 ModelCutover 管理", deployment.Name),
			})
			continue
		}

		pods, podErr := o.Workloads.PodsFor(ctx, deployment)
		if podErr != nil {
			return nil, nil, podErr
		}

		view := deploymentViewOf(deployment, pods)
		// 目标 release 的模板哈希必须与本次期望一致，否则说明对象被改过。
		if view.Release == targetRelease && view.TemplateHash != targetTemplateHash {
			problems = append(problems, Problem{
				Reason: v1alpha1.ReasonContentDrift,
				Detail: fmt.Sprintf("Deployment %s 的 template-hash 与期望不一致，受管模板被外部修改", deployment.Name),
			})
		}
		views = append(views, view)
	}

	slices.SortFunc(views, func(left, right DeploymentView) int {
		return cmp.Compare(left.Release, right.Release)
	})
	return views, problems, nil
}

// acceptForRelease 对一个 release 的全部就绪 Pod 做真实生成验收。
//
// 验收结论绑定 Pod UID、容器 ID 与重启次数：任意一项变化都重新验收。
func (o *Observer) acceptForRelease(
	ctx context.Context,
	cr *v1alpha1.ModelCutover,
	release string,
	deployments []DeploymentView,
	runtimeSpec v1alpha1.RuntimeSpec,
) AcceptanceReport {
	report := AcceptanceReport{
		AcceptedPods: map[types.UID]struct{}{},
		Failures:     map[types.UID]accept.Verdict{},
	}
	if release == "" {
		return report
	}

	view, ok := findDeployment(deployments, release)
	if !ok {
		return report
	}

	config := accept.Config{
		Path:          runtimeSpec.PathOrDefault(),
		Model:         runtimeSpec.Model,
		AuthSecretRef: runtimeSpec.AuthSecretRef,
		Timeout:       acceptanceTimeout(cr.Spec.TimeBudget),
	}

	candidates := make([]workload.Pod, 0, len(view.Pods))
	for _, pod := range view.Pods {
		if pod.Terminating || !pod.Ready {
			continue
		}
		candidates = append(candidates, pod)
	}
	slices.SortFunc(candidates, func(left, right workload.Pod) int {
		return cmp.Compare(left.Name, right.Name)
	})

	verdicts := make([]accept.Verdict, len(candidates))
	semaphore := make(chan struct{}, accept.Concurrency)
	var waitGroup sync.WaitGroup
	for i := range candidates {
		pod := candidates[i]
		if cached, ok := o.evidence.get(release, pod); ok {
			verdicts[i] = cached
			continue
		}
		waitGroup.Add(1)
		go func(index int, candidatePod workload.Pod) {
			defer waitGroup.Done()
			semaphore <- struct{}{}
			defer func() { <-semaphore }()

			verdict := o.Verifier.Verify(ctx, accept.Target{
				Namespace: cr.Namespace,
				PodIP:     candidatePod.PodIP,
				Port:      runtimeSpec.PortOrDefault(),
			}, config)
			o.evidence.put(cr.UID, release, candidatePod, verdict)
			verdicts[index] = verdict
		}(i, pod)
	}
	waitGroup.Wait()

	report.ReadyPods = len(candidates)
	for i, pod := range candidates {
		verdict := verdicts[i]
		switch {
		case verdict.Accepted:
			report.AcceptedPods[pod.UID] = struct{}{}
		case verdict.Failure != accept.FailureNone && verdict.Failure != accept.FailurePodIPMissing:
			report.Failures[pod.UID] = verdict
		}
	}
	report.Complete = report.ReadyPods > 0 &&
		len(report.AcceptedPods) == report.ReadyPods &&
		len(report.Failures) == 0
	return report
}

// observeEndpoints 统计稳定 Service 当前接流的端点。
//
// 端点语义只有一份实现（traffic.CountEndpoints），这里只做「入口指向哪个 release」
// 到「目标 Pod 集合」的映射。
func (o *Observer) observeEndpoints(
	ctx context.Context,
	cr *v1alpha1.ModelCutover,
	service *corev1.Service,
	deployments []DeploymentView,
) (traffic.EndpointCounts, error) {
	if service == nil {
		return traffic.EndpointCounts{}, nil
	}

	targetRelease := traffic.CurrentRelease(service)
	targetPods := podUIDsOfRelease(deployments, targetRelease)
	return o.Traffic.CountEndpoints(ctx, cr, targetPods)
}

// acceptanceTimeout 返回单次验收请求的超时。
//
// 取发布预算与 30 秒的较小值：预算本身就短时，单次验收不能比整个发布还慢。
func acceptanceTimeout(budget v1alpha1.TimeBudget) time.Duration {
	const maxAcceptanceTimeout = 30 * time.Second
	rollout := budget.RolloutDuration()
	if rollout < maxAcceptanceTimeout {
		return rollout
	}
	return maxAcceptanceTimeout
}

// deploymentViewOf 把一个 Deployment 及其 Pod 转成观察结果。
func deploymentViewOf(deployment *appsv1.Deployment, pods []workload.Pod) DeploymentView {
	replicas := int32(0)
	if deployment.Spec.Replicas != nil {
		replicas = *deployment.Spec.Replicas
	}
	view := DeploymentView{
		Release:            deployment.Labels[v1alpha1.LabelRelease],
		Generation:         deployment.Generation,
		ObservedGeneration: deployment.Status.ObservedGeneration,
		Replicas:           replicas,
		ReadyReplicas:      deployment.Status.ReadyReplicas,
		TemplateHash:       deployment.Annotations[v1alpha1.AnnotationTemplateHash],
		Pods:               pods,
	}
	if view.Release == "" {
		view.Release = deployment.Spec.Template.Labels[v1alpha1.LabelRelease]
	}
	return view
}

// findDeployment 按 release 查找观察结果。
func findDeployment(deployments []DeploymentView, release string) (DeploymentView, bool) {
	for _, view := range deployments {
		if view.Release == release {
			return view, true
		}
	}
	return DeploymentView{}, false
}

// podUIDsOfRelease 返回某个 release 的全部 Pod UID。
func podUIDsOfRelease(deployments []DeploymentView, release string) map[types.UID]struct{} {
	out := map[types.UID]struct{}{}
	view, ok := findDeployment(deployments, release)
	if !ok {
		return out
	}
	for _, pod := range view.Pods {
		out[pod.UID] = struct{}{}
	}
	return out
}

// targetRecordOf 把有效模板与标识组装成冻结的目标记录。
func targetRecordOf(
	template *corev1.PodTemplateSpec,
	releaseIdentity identity.ReleaseIdentity,
	cr *v1alpha1.ModelCutover,
) (v1alpha1.TargetRecord, error) {
	raw, err := v1alpha1.RawPodTemplateSpec(template)
	if err != nil {
		return v1alpha1.TargetRecord{}, fmt.Errorf("observe: 序列化目标模板失败: %w", err)
	}
	return v1alpha1.TargetRecord{
		Revision:     releaseIdentity.RevisionDigest,
		Release:      releaseIdentity.Release,
		TemplateHash: releaseIdentity.TemplateHash,
		Template:     raw,
		Runtime:      cr.Spec.Runtime.Snapshot(),
		GPUMode:      cr.Spec.GPU.ModeOrDefault(),
		GPUResource:  releaseIdentity.GPUResource,
		Fingerprint:  releaseIdentity.Fingerprint,
	}, nil
}

// activeTargetOf 返回当前需要核对漂移与验收的目标：操作未终结时优先用冻结目标。
func activeTargetOf(operation *v1alpha1.OperationRecord, specTarget v1alpha1.TargetRecord) v1alpha1.TargetRecord {
	if operation != nil && operation.InFlight() && operation.Target.Release != "" {
		return operation.Target
	}
	return specTarget
}

// targetRuntimeOf 返回冻结目标使用的运行配置；快照为空时退回当前 spec。
func targetRuntimeOf(operation *v1alpha1.OperationRecord, fallback v1alpha1.RuntimeSpec) v1alpha1.RuntimeSpec {
	if operation == nil {
		return fallback
	}
	snapshotRuntime := operation.Target.Runtime.AsSpec()
	if snapshotRuntime == (v1alpha1.RuntimeSpec{}) {
		return fallback
	}
	return snapshotRuntime
}

// baselineReleaseOf 返回操作基线对应的 release。
func baselineReleaseOf(operation *v1alpha1.OperationRecord) string {
	if operation == nil {
		return ""
	}
	if operation.Recovery != nil && operation.Recovery.BaselineRelease != "" {
		return operation.Recovery.BaselineRelease
	}
	if operation.Baseline != nil {
		return operation.Baseline.Target.Release
	}
	return ""
}

// baselineRuntimeOf 返回基线使用的运行配置；快照为空时退回当前 spec。
func baselineRuntimeOf(operation *v1alpha1.OperationRecord, fallback v1alpha1.RuntimeSpec) v1alpha1.RuntimeSpec {
	if operation == nil || operation.Baseline == nil {
		return fallback
	}
	snapshotRuntime := operation.Baseline.Target.Runtime.AsSpec()
	if snapshotRuntime == (v1alpha1.RuntimeSpec{}) {
		return fallback
	}
	return snapshotRuntime
}
