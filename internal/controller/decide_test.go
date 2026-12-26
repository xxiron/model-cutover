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
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/xxiron/model-cutover/api/v1alpha1"
	"github.com/xxiron/model-cutover/internal/accept"
	"github.com/xxiron/model-cutover/internal/identity"
	"github.com/xxiron/model-cutover/internal/traffic"
	"github.com/xxiron/model-cutover/internal/workload"
)

// 决策测试完全离线：不建集群、不发 HTTP、不读真实时间。
// 每个用例只构造 Snapshot，然后断言「这一轮唯一动作」与写出的记录。

const testRevision = "sha256:3f9a1c0d8b2e4f60718293a4b5c6d7e8f90a1b2c3d4e5f60718293a4b5c6d7e8"

// testNow 是所有用例的固定时钟起点。
func testNow() time.Time {
	return time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
}

// testTemplate 返回一个满足准入契约的最小模板。
//
// 探针必须带合法 handler：空 Probe 会被 apiserver 拒绝，envtest 用例会因此看不出真实原因。
func testTemplate() *corev1.PodTemplateSpec {
	probe := &corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{
			HTTPGet: &corev1.HTTPGetAction{Path: "/v1/models", Port: intstr.FromString(v1alpha1.ServingPortName)},
		},
	}
	return &corev1.PodTemplateSpec{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name:  "engine",
				Image: "example/engine:1",
				Ports: []corev1.ContainerPort{{
					Name:          v1alpha1.ServingPortName,
					ContainerPort: 8000,
				}},
				StartupProbe:   probe,
				ReadinessProbe: probe.DeepCopy(),
			}},
		},
	}
}

// testCR 返回一份合法的 CR。
func testCR() *v1alpha1.ModelCutover {
	raw, err := v1alpha1.RawPodTemplateSpec(testTemplate())
	if err != nil {
		panic(err)
	}
	return &v1alpha1.ModelCutover{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "demo",
			Namespace:  "default",
			UID:        types.UID("uid-demo"),
			Generation: 1,
		},
		Spec: v1alpha1.ModelCutoverSpec{
			Revision:       testRevision,
			Template:       *raw,
			Replicas:       1,
			ServicePort:    8000,
			UpdateStrategy: v1alpha1.UpdateStrategySurge,
			Runtime: v1alpha1.RuntimeSpec{
				Protocol: v1alpha1.ProtocolOpenAI,
				Model:    "demo-model",
				Path:     v1alpha1.InferencePathChatCompletions,
				Port:     8000,
			},
			TimeBudget: v1alpha1.TimeBudget{
				RolloutSeconds:     1800,
				RecoverySeconds:    900,
				CleanupSeconds:     300,
				PropagationSeconds: new(int32(10)),
			},
		},
	}
}

// testSnapshot 用 CR 构造一份空现场。
func testSnapshot(t *testing.T, cr *v1alpha1.ModelCutover) Snapshot {
	t.Helper()
	template, releaseIdentity, err := identity.EffectiveTemplate(&cr.Spec)
	if err != nil {
		t.Fatalf("构造有效模板失败: %v", err)
	}
	target, err := targetRecordOf(template, releaseIdentity, cr)
	if err != nil {
		t.Fatalf("构造目标记录失败: %v", err)
	}
	return Snapshot{Now: testNow(), CR: cr, Target: target}
}

// deploymentView 构造一个 Deployment 观察结果。
func deploymentView(release string, replicas, ready int32, pods ...workload.Pod) DeploymentView {
	return DeploymentView{
		Release:            release,
		Generation:         1,
		ObservedGeneration: 1,
		Replicas:           replicas,
		ReadyReplicas:      ready,
		Pods:               pods,
	}
}

// readyPod 构造一个就绪 Pod 观察结果。
func readyPod(name string) workload.Pod {
	return workload.Pod{
		Name:        name,
		UID:         types.UID("uid-" + name),
		PodIP:       "10.0.0.10",
		Ready:       true,
		ContainerID: "containerd://abc",
	}
}

// acceptedReport 构造一份全部通过的验收结果。
func acceptedReport(pods ...workload.Pod) AcceptanceReport {
	report := AcceptanceReport{
		ReadyPods:    len(pods),
		AcceptedPods: map[types.UID]struct{}{},
		Failures:     map[types.UID]accept.Verdict{},
	}
	for _, pod := range pods {
		report.AcceptedPods[pod.UID] = struct{}{}
	}
	report.Complete = len(pods) > 0
	return report
}

// inFlightOperation 构造一次进行中的发布。
func inFlightOperation(snapshot Snapshot, strategy v1alpha1.UpdateStrategy) *v1alpha1.OperationRecord {
	return &v1alpha1.OperationRecord{
		ID:        "op-1",
		Target:    snapshot.Target,
		Replicas:  snapshot.CR.Spec.ReplicasOrDefault(),
		Strategy:  strategy,
		StartedAt: timePtr(testNow()),
		Deadline:  timePtr(testNow().Add(time.Hour)),
	}
}

// TestDecideFirstDeployAcceptsOperation 验证首次部署先持久化操作，不产生资源副作用。
func TestDecideFirstDeployAcceptsOperation(t *testing.T) {
	cr := testCR()
	snapshot := testSnapshot(t, cr)

	decision := Decide(snapshot)

	if decision.Action.Kind != ActionAcceptOperation {
		t.Fatalf("期望受理操作，实际 %q（%s）", decision.Action.Kind, decision.Explanation)
	}
	if decision.Status.Operation == nil {
		t.Fatal("受理后必须有 operation 记录")
	}
	if decision.Status.LastAttempt == nil {
		t.Fatal("受理时必须记录 lastAttempt 的身份与重试标识")
	}
	if decision.Status.Phase != v1alpha1.PhaseUpdating {
		t.Fatalf("期望阶段 Updating，实际 %q", decision.Status.Phase)
	}
}

// TestDecideCreatesCandidate 验证有进行中操作但还没有 Deployment 时创建候选。
func TestDecideCreatesCandidate(t *testing.T) {
	cr := testCR()
	snapshot := testSnapshot(t, cr)
	cr.Status.Operation = inFlightOperation(snapshot, v1alpha1.UpdateStrategySurge)

	decision := Decide(snapshot)

	if decision.Action.Kind != ActionCreateDeployment {
		t.Fatalf("期望创建候选，实际 %q（%s）", decision.Action.Kind, decision.Explanation)
	}
	if decision.Action.Release != snapshot.Target.Release {
		t.Fatalf("创建目标应是 %s，实际 %s", snapshot.Target.Release, decision.Action.Release)
	}
	if decision.Action.OperationID != "op-1" {
		t.Fatalf("创建动作必须带 operation ID，实际 %q", decision.Action.OperationID)
	}
}

// TestDecideWaitsForCandidateReady 验证候选未就绪时只等待。
func TestDecideWaitsForCandidateReady(t *testing.T) {
	cr := testCR()
	snapshot := testSnapshot(t, cr)
	cr.Status.Operation = inFlightOperation(snapshot, v1alpha1.UpdateStrategySurge)
	snapshot.Deployments = []DeploymentView{deploymentView(snapshot.Target.Release, 1, 0)}

	decision := Decide(snapshot)

	if decision.Action.Kind != ActionNone {
		t.Fatalf("期望只等待，实际 %q", decision.Action.Kind)
	}
	if decision.Status.Reason != v1alpha1.ReasonWaitingForCandidate {
		t.Fatalf("期望原因 WaitingForCandidate，实际 %q", decision.Status.Reason)
	}
}

// TestDecideBeginsRecoveryOnAcceptanceFailure 验证验收失败进入恢复而不是切流。
func TestDecideBeginsRecoveryOnAcceptanceFailure(t *testing.T) {
	cr := testCR()
	cr.Status.Stable = &v1alpha1.StableRecord{
		Target:   v1alpha1.TargetRecord{Release: "baseline", Fingerprint: "fp-baseline"},
		Replicas: 1,
	}
	snapshot := testSnapshot(t, cr)
	pod := readyPod("candidate-0")
	cr.Status.Operation = inFlightOperation(snapshot, v1alpha1.UpdateStrategySurge)
	snapshot.Deployments = []DeploymentView{
		deploymentView(snapshot.Target.Release, 1, 1, pod),
		deploymentView("baseline", 1, 1, readyPod("baseline-0")),
	}
	snapshot.TargetAcceptance = AcceptanceReport{
		ReadyPods:    1,
		AcceptedPods: map[types.UID]struct{}{},
		Failures:     map[types.UID]accept.Verdict{pod.UID: {Failure: accept.FailureUnreachable}},
	}

	decision := Decide(snapshot)

	if decision.Action.Kind != ActionBeginRecovery {
		t.Fatalf("期望进入恢复，实际 %q（%s）", decision.Action.Kind, decision.Explanation)
	}
	if decision.Status.Phase != v1alpha1.PhaseRecovering {
		t.Fatalf("期望阶段 Recovering，实际 %q", decision.Status.Phase)
	}
	if decision.Status.Operation.Recovery == nil {
		t.Fatal("恢复必须被持久化成事实")
	}
}

// TestDecideSwitchesServiceAfterAcceptance 验证验收通过后才切流。
func TestDecideSwitchesServiceAfterAcceptance(t *testing.T) {
	cr := testCR()
	snapshot := testSnapshot(t, cr)
	pod := readyPod("candidate-0")
	cr.Status.Operation = inFlightOperation(snapshot, v1alpha1.UpdateStrategySurge)
	snapshot.Deployments = []DeploymentView{deploymentView(snapshot.Target.Release, 1, 1, pod)}
	snapshot.TargetAcceptance = acceptedReport(pod)

	decision := Decide(snapshot)

	if decision.Action.Kind != ActionSwitchService {
		t.Fatalf("期望切流，实际 %q（%s）", decision.Action.Kind, decision.Explanation)
	}
	if decision.Action.Release != snapshot.Target.Release {
		t.Fatalf("切流目标应是 %s，实际 %s", snapshot.Target.Release, decision.Action.Release)
	}
}

// TestDecideCommitsAfterEndpointsConfirmed 验证端点收敛后才提交，并写入 stable。
func TestDecideCommitsAfterEndpointsConfirmed(t *testing.T) {
	cr := testCR()
	snapshot := testSnapshot(t, cr)
	pod := readyPod("candidate-0")
	cr.Status.Operation = inFlightOperation(snapshot, v1alpha1.UpdateStrategySurge)
	cr.Status.Operation.SwitchedAt = timePtr(testNow().Add(-time.Minute))
	snapshot.ServiceRelease = snapshot.Target.Release
	snapshot.Deployments = []DeploymentView{deploymentView(snapshot.Target.Release, 1, 1, pod)}
	snapshot.TargetAcceptance = acceptedReport(pod)
	snapshot.Endpoints = traffic.EndpointCounts{TargetEndpoints: 1}

	decision := Decide(snapshot)

	if decision.Action.Kind != ActionCommitStable {
		t.Fatalf("期望提交，实际 %q（%s）", decision.Action.Kind, decision.Explanation)
	}
	if decision.Status.Stable == nil {
		t.Fatal("提交必须写入 stable 记录")
	}
	if decision.Status.Stable.Target.Release != snapshot.Target.Release {
		t.Fatalf("stable release 应为 %s，实际 %s",
			snapshot.Target.Release, decision.Status.Stable.Target.Release)
	}
	if decision.Status.Operation.Result != v1alpha1.ResultSucceeded {
		t.Fatalf("操作结果应为 Succeeded，实际 %q", decision.Status.Operation.Result)
	}
}

// TestDecideBeginsRecoveryOnDeadline 验证发布期限到期锁定恢复。
func TestDecideBeginsRecoveryOnDeadline(t *testing.T) {
	cr := testCR()
	cr.Status.Stable = &v1alpha1.StableRecord{
		Target:   v1alpha1.TargetRecord{Release: "baseline", Fingerprint: "fp-baseline"},
		Replicas: 1,
	}
	snapshot := testSnapshot(t, cr)
	operation := inFlightOperation(snapshot, v1alpha1.UpdateStrategySurge)
	operation.Deadline = timePtr(testNow().Add(-time.Second))
	operation.Baseline = cr.Status.Stable.DeepCopy()
	cr.Status.Operation = operation
	snapshot.Deployments = []DeploymentView{deploymentView("baseline", 1, 1, readyPod("baseline-0"))}

	decision := Decide(snapshot)

	if decision.Action.Kind != ActionBeginRecovery {
		t.Fatalf("期望进入恢复，实际 %q（%s）", decision.Action.Kind, decision.Explanation)
	}
	if decision.Status.Operation.Recovery.BaselineRelease != "baseline" {
		t.Fatalf("恢复基线应为 baseline，实际 %q", decision.Status.Operation.Recovery.BaselineRelease)
	}
}

// TestDecideRecoverySwitchesBack 验证恢复时先确认基线可用，再切回入口。
func TestDecideRecoverySwitchesBack(t *testing.T) {
	cr := testCR()
	baselineTarget := v1alpha1.TargetRecord{Release: "baseline", Fingerprint: "fp-baseline"}
	cr.Status.Stable = &v1alpha1.StableRecord{Target: baselineTarget, Replicas: 1}
	snapshot := testSnapshot(t, cr)
	operation := inFlightOperation(snapshot, v1alpha1.UpdateStrategySurge)
	operation.Recovery = &v1alpha1.RecoveryRecord{
		Reason:          v1alpha1.ReasonRolloutTimedOut,
		StartedAt:       timePtr(testNow()),
		Deadline:        timePtr(testNow().Add(time.Minute)),
		BaselineRelease: "baseline",
	}
	operation.Baseline = cr.Status.Stable.DeepCopy()
	cr.Status.Operation = operation
	baselinePod := readyPod("baseline-0")
	snapshot.Deployments = []DeploymentView{deploymentView("baseline", 1, 1, baselinePod)}
	snapshot.BaselineAcceptance = acceptedReport(baselinePod)
	snapshot.ServiceRelease = snapshot.Target.Release

	decision := Decide(snapshot)

	if decision.Action.Kind != ActionSwitchService {
		t.Fatalf("期望切回基线，实际 %q（%s）", decision.Action.Kind, decision.Explanation)
	}
	if decision.Action.Release != "baseline" {
		t.Fatalf("恢复目标应是 baseline，实际 %s", decision.Action.Release)
	}
}

// TestDecideFirstDeployFailureWithoutBaseline 验证首次失败时先停候选再判失败。
func TestDecideFirstDeployFailureWithoutBaseline(t *testing.T) {
	cr := testCR()
	snapshot := testSnapshot(t, cr)
	operation := inFlightOperation(snapshot, v1alpha1.UpdateStrategySurge)
	operation.Recovery = &v1alpha1.RecoveryRecord{
		Reason:    v1alpha1.ReasonRolloutTimedOut,
		StartedAt: timePtr(testNow()),
		Deadline:  timePtr(testNow().Add(time.Minute)),
	}
	cr.Status.Operation = operation
	snapshot.Deployments = []DeploymentView{deploymentView(snapshot.Target.Release, 1, 0)}

	decision := Decide(snapshot)

	if decision.Action.Kind != ActionScaleDeployment || decision.Action.Replicas != 0 {
		t.Fatalf("期望归零失败候选，实际 %q replicas=%d", decision.Action.Kind, decision.Action.Replicas)
	}
}

// TestDecideAlignsReplicasWhenContentUnchanged 验证同版只对齐副本。
func TestDecideAlignsReplicasWhenContentUnchanged(t *testing.T) {
	cr := testCR()
	cr.Spec.Replicas = 2
	snapshot := testSnapshot(t, cr)
	cr.Status.Stable = &v1alpha1.StableRecord{
		Target:   snapshot.Target,
		Replicas: 1,
	}
	pod := readyPod("stable-0")
	snapshot.Deployments = []DeploymentView{deploymentView(snapshot.Target.Release, 1, 1, pod)}
	snapshot.TargetAcceptance = acceptedReport(pod)

	decision := Decide(snapshot)

	if decision.Action.Kind != ActionScaleDeployment {
		t.Fatalf("期望调整副本，实际 %q（%s）", decision.Action.Kind, decision.Explanation)
	}
	if decision.Action.Replicas != 2 {
		t.Fatalf("目标副本应为 2，实际 %d", decision.Action.Replicas)
	}
}

// TestDecideAcceptsNewContent 验证内容变化时受理新操作。
func TestDecideAcceptsNewContent(t *testing.T) {
	cr := testCR()
	snapshot := testSnapshot(t, cr)
	cr.Status.Stable = &v1alpha1.StableRecord{
		Target:   v1alpha1.TargetRecord{Release: "old", Fingerprint: "fp-old"},
		Replicas: 1,
	}
	snapshot.Deployments = []DeploymentView{deploymentView("old", 1, 1, readyPod("old-0"))}

	decision := Decide(snapshot)

	if decision.Action.Kind != ActionAcceptOperation {
		t.Fatalf("期望受理新内容，实际 %q（%s）", decision.Action.Kind, decision.Explanation)
	}
	if decision.Status.Operation.Baseline == nil {
		t.Fatal("受理时必须冻结基线")
	}
}

// TestDecideBlocksSameFailedContent 验证同一失败内容不自动重发。
func TestDecideBlocksSameFailedContent(t *testing.T) {
	cr := testCR()
	snapshot := testSnapshot(t, cr)
	cr.Status.LastAttempt = &v1alpha1.AttemptRecord{
		Fingerprint: snapshot.Target.Fingerprint,
		Result:      v1alpha1.ResultFailed,
	}

	decision := Decide(snapshot)

	if decision.Action.Kind != ActionNone {
		t.Fatalf("期望阻断，实际 %q", decision.Action.Kind)
	}
	if decision.Status.Phase != v1alpha1.PhaseBlocked {
		t.Fatalf("期望阶段 Blocked，实际 %q", decision.Status.Phase)
	}

	// 换一个新的重试标识后授权再试一次。
	cr.Spec.RetryToken = "retry-2"
	snapshot = testSnapshot(t, cr)
	decision = Decide(snapshot)
	if decision.Action.Kind != ActionAcceptOperation {
		t.Fatalf("新重试标识应授权再试，实际 %q", decision.Action.Kind)
	}
}

// TestDecideCleanupSequence 验证收尾顺序：归零、等 Pod、删除、释放操作。
func TestDecideCleanupSequence(t *testing.T) {
	cr := testCR()
	snapshot := testSnapshot(t, cr)
	cr.Status.Stable = &v1alpha1.StableRecord{
		Target:   v1alpha1.TargetRecord{Release: "new", Fingerprint: "fp-new"},
		Replicas: 1,
	}
	cr.Status.Operation = &v1alpha1.OperationRecord{
		ID:              "op-1",
		Target:          v1alpha1.TargetRecord{Release: "new"},
		Replicas:        1,
		Strategy:        v1alpha1.UpdateStrategySurge,
		Result:          v1alpha1.ResultSucceeded,
		CleanupDeadline: timePtr(testNow().Add(time.Minute)),
	}
	snapshot.Deployments = []DeploymentView{
		deploymentView("old", 1, 1, readyPod("old-0")),
		deploymentView("new", 1, 1, readyPod("new-0")),
	}

	decision := Decide(snapshot)
	if decision.Action.Kind != ActionScaleDeployment || decision.Action.Release != "old" {
		t.Fatalf("期望先把旧版归零，实际 %q release=%s", decision.Action.Kind, decision.Action.Release)
	}

	snapshot.Deployments[0] = deploymentView("old", 0, 0, readyPod("old-0"))
	decision = Decide(snapshot)
	if decision.Action.Kind != ActionNone {
		t.Fatalf("旧版还有 Pod 时只能等待，实际 %q", decision.Action.Kind)
	}

	snapshot.Deployments[0] = deploymentView("old", 0, 0)
	decision = Decide(snapshot)
	if decision.Action.Kind != ActionDeleteDeployment || decision.Action.Release != "old" {
		t.Fatalf("期望删除已归零的旧版，实际 %q", decision.Action.Kind)
	}

	snapshot.Deployments = snapshot.Deployments[1:]
	decision = Decide(snapshot)
	if decision.Action.Kind != ActionFinishOperation {
		t.Fatalf("期望释放操作，实际 %q", decision.Action.Kind)
	}
	if decision.Status.Operation != nil {
		t.Fatal("收尾完成后必须清空 operation")
	}
	if decision.Status.Phase != v1alpha1.PhaseReady {
		t.Fatalf("期望阶段 Ready，实际 %q", decision.Status.Phase)
	}
}

// TestDecideBlocksOnProblem 验证归属/内容漂移时不做任何危险动作。
func TestDecideBlocksOnProblem(t *testing.T) {
	cr := testCR()
	snapshot := testSnapshot(t, cr)
	cr.Status.Operation = inFlightOperation(snapshot, v1alpha1.UpdateStrategySurge)
	snapshot.Problems = []Problem{{Reason: v1alpha1.ReasonOwnershipDrift, Detail: "Service 不归本 CR"}}

	decision := Decide(snapshot)

	if decision.Action.Kind != ActionNone {
		t.Fatalf("现场不可信时不能产生动作，实际 %q", decision.Action.Kind)
	}
	if decision.Status.Phase != v1alpha1.PhaseBlocked {
		t.Fatalf("期望阶段 Blocked，实际 %q", decision.Status.Phase)
	}
}

// TestDecideScaleInFirstStopsBaselineFirst 验证 Scale-in-First 先停旧。
func TestDecideScaleInFirstStopsBaselineFirst(t *testing.T) {
	cr := testCR()
	cr.Status.Stable = &v1alpha1.StableRecord{
		Target:   v1alpha1.TargetRecord{Release: "baseline", Fingerprint: "fp-baseline"},
		Replicas: 1,
	}
	snapshot := testSnapshot(t, cr)
	operation := inFlightOperation(snapshot, v1alpha1.UpdateStrategyScaleInFirst)
	operation.Baseline = cr.Status.Stable.DeepCopy()
	cr.Status.Operation = operation
	snapshot.Deployments = []DeploymentView{deploymentView("baseline", 1, 1, readyPod("baseline-0"))}

	decision := Decide(snapshot)

	if decision.Action.Kind != ActionScaleDeployment || decision.Action.Release != "baseline" {
		t.Fatalf("期望先停旧版，实际 %q release=%s", decision.Action.Kind, decision.Action.Release)
	}
	if decision.Action.Replicas != 0 {
		t.Fatalf("旧版应归零，实际 %d", decision.Action.Replicas)
	}
}

// TestDecideUpdatesStableReplicas 验证同版规模收敛后更新 stable 的规模。
func TestDecideUpdatesStableReplicas(t *testing.T) {
	cr := testCR()
	snapshot := testSnapshot(t, cr)
	cr.Status.Stable = &v1alpha1.StableRecord{
		Target:   snapshot.Target,
		Replicas: 0,
	}
	pod := readyPod("stable-0")
	snapshot.Deployments = []DeploymentView{deploymentView(snapshot.Target.Release, 1, 1, pod)}
	snapshot.TargetAcceptance = acceptedReport(pod)

	decision := Decide(snapshot)

	if decision.Action.Kind != ActionUpdateStableReplicas {
		t.Fatalf("期望更新 stable 规模，实际 %q（%s）", decision.Action.Kind, decision.Explanation)
	}
}

// TestSnapshotDeploymentLookup 验证现场查找按 release 匹配。
func TestSnapshotDeploymentLookup(t *testing.T) {
	view := deploymentView("r1", 1, 1)
	snapshot := Snapshot{Deployments: []DeploymentView{view}}
	if _, ok := snapshot.deploymentFor("r1"); !ok {
		t.Fatal("应能找到 r1")
	}
	if _, ok := snapshot.deploymentFor("r2"); ok {
		t.Fatal("不应找到 r2")
	}
}

// TestBlocksRetryIgnoresSucceeded 验证成功结果不阻断后续发布。
func TestBlocksRetryIgnoresSucceeded(t *testing.T) {
	cr := testCR()
	snapshot := testSnapshot(t, cr)
	attempt := &v1alpha1.AttemptRecord{
		Fingerprint: snapshot.Target.Fingerprint,
		Result:      v1alpha1.ResultSucceeded,
	}
	if blocksRetry(attempt, snapshot) {
		t.Fatal("成功结果不应阻断")
	}
	if !blocksRetry(&v1alpha1.AttemptRecord{
		Fingerprint: snapshot.Target.Fingerprint,
		Result:      v1alpha1.ResultRolledBack,
	}, snapshot) {
		t.Fatal("同一内容的回滚结果应阻断")
	}
}

// TestEndpointConfirmation 验证端点确认要求目标数量精确匹配且没有非目标端点。
func TestEndpointConfirmation(t *testing.T) {
	snapshot := Snapshot{
		ServiceRelease: "r1",
		Endpoints:      traffic.EndpointCounts{TargetEndpoints: 2},
	}
	if !endpointsConfirmed(snapshot, "r1", 2) {
		t.Fatal("精确匹配时应确认")
	}
	if endpointsConfirmed(snapshot, "r1", 1) {
		t.Fatal("数量不符时不应确认")
	}
	snapshot.Endpoints.ForeignEndpoints = 1
	if endpointsConfirmed(snapshot, "r1", 2) {
		t.Fatal("仍有非目标端点时不应确认")
	}
}

// TestFinishWithResidueClearsOperation 验证收尾豁免：记录残留并释放 operation。
func TestFinishWithResidueClearsOperation(t *testing.T) {
	cr := testCR()
	snapshot := testSnapshot(t, cr)
	cr.Status.Phase = v1alpha1.PhaseUpdating
	cr.Status.Operation = &v1alpha1.OperationRecord{
		ID:              "op-1",
		Target:          snapshot.Target,
		Result:          v1alpha1.ResultSucceeded,
		CleanupDeadline: timePtr(testNow().Add(time.Minute)),
	}
	cr.Status.LastAttempt = &v1alpha1.AttemptRecord{
		Fingerprint: snapshot.Target.Fingerprint,
		Result:      v1alpha1.ResultSucceeded,
	}

	status := finishWithResidue(snapshot, "old-release", errors.New("forbidden"))

	if status.Operation != nil {
		t.Fatal("收尾豁免后必须清空 operation")
	}
	if status.LastAttempt == nil || status.LastAttempt.Residue == "" {
		t.Fatal("必须把残留摘要记进 lastAttempt")
	}
	if status.Phase != v1alpha1.PhaseReady {
		t.Fatalf("业务成功后阶段应为 Ready，实际 %q", status.Phase)
	}
}

// TestBlockedStatusForApplyError 验证资源动作失败时按错误类型给出原因。
func TestBlockedStatusForApplyError(t *testing.T) {
	cr := testCR()
	snapshot := testSnapshot(t, cr)

	status := blockedStatusForApplyError(snapshot, workload.ErrContentDrift)
	if status.Phase != v1alpha1.PhaseBlocked {
		t.Fatalf("期望阶段 Blocked，实际 %q", status.Phase)
	}
	if status.Reason != v1alpha1.ReasonContentDrift {
		t.Fatalf("期望原因 ContentDrift，实际 %q", status.Reason)
	}
}

// TestDecideRecordsFailureActionOnTerminalFailures 验证恢复超时、恢复受阻与首次无基线收尾均产出 ActionRecordFailure。
func TestDecideRecordsFailureActionOnTerminalFailures(t *testing.T) {
	t.Run("恢复预算到期", func(t *testing.T) {
		cr := testCR()
		snapshot := testSnapshot(t, cr)
		operation := inFlightOperation(snapshot, v1alpha1.UpdateStrategySurge)
		operation.Recovery = &v1alpha1.RecoveryRecord{
			Reason:    v1alpha1.ReasonRolloutTimedOut,
			StartedAt: timePtr(testNow().Add(-20 * time.Minute)),
			Deadline:  timePtr(testNow().Add(-time.Second)),
		}
		cr.Status.Operation = operation
		cr.Status.LastAttempt = &v1alpha1.AttemptRecord{Fingerprint: snapshot.Target.Fingerprint}

		decision := Decide(snapshot)
		if decision.Action.Kind != ActionRecordFailure {
			t.Fatalf("期望产出 ActionRecordFailure，实际 %q", decision.Action.Kind)
		}
		if decision.Status.Phase != v1alpha1.PhaseBlocked || decision.Status.Reason != v1alpha1.ReasonRecoveryTimedOut {
			t.Fatalf("期望 Blocked/RecoveryTimedOut，实际 %s/%s", decision.Status.Phase, decision.Status.Reason)
		}
		if decision.Status.Operation.Result != v1alpha1.ResultFailed {
			t.Fatalf("期望结果 Failed，实际 %q", decision.Status.Operation.Result)
		}
	})

	t.Run("Surge 基线不可用且无停机授权", func(t *testing.T) {
		cr := testCR()
		baselineTarget := v1alpha1.TargetRecord{Release: "baseline", Fingerprint: "fp-baseline"}
		snapshot := testSnapshot(t, cr)
		operation := inFlightOperation(snapshot, v1alpha1.UpdateStrategySurge)
		operation.Baseline = &v1alpha1.StableRecord{Target: baselineTarget, Replicas: 1}
		operation.Recovery = &v1alpha1.RecoveryRecord{
			Reason:          v1alpha1.ReasonAcceptanceFailed,
			StartedAt:       timePtr(testNow()),
			Deadline:        timePtr(testNow().Add(time.Minute)),
			BaselineRelease: "baseline",
		}
		cr.Status.Operation = operation

		decision := Decide(snapshot)
		if decision.Action.Kind != ActionRecordFailure {
			t.Fatalf("期望产出 ActionRecordFailure，实际 %q", decision.Action.Kind)
		}
		if decision.Status.Reason != v1alpha1.ReasonRecoveryBlocked {
			t.Fatalf("期望原因 RecoveryBlocked，实际 %q", decision.Status.Reason)
		}
	})

	t.Run("首次部署失败归零并撤路由后记录失败", func(t *testing.T) {
		cr := testCR()
		snapshot := testSnapshot(t, cr)
		operation := inFlightOperation(snapshot, v1alpha1.UpdateStrategySurge)
		operation.Recovery = &v1alpha1.RecoveryRecord{
			Reason:    v1alpha1.ReasonAcceptanceFailed,
			StartedAt: timePtr(testNow()),
			Deadline:  timePtr(testNow().Add(time.Minute)),
		}
		cr.Status.Operation = operation
		snapshot.Deployments = []DeploymentView{deploymentView(snapshot.Target.Release, 0, 0)}

		decision := Decide(snapshot)
		if decision.Action.Kind != ActionRecordFailure {
			t.Fatalf("期望产出 ActionRecordFailure，实际 %q", decision.Action.Kind)
		}
		if decision.Status.Reason != v1alpha1.ReasonNoBaseline {
			t.Fatalf("期望原因 NoBaseline，实际 %q", decision.Status.Reason)
		}
	})
}
