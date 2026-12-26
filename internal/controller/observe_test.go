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
	"sync"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/xxiron/model-cutover/api/v1alpha1"
	"github.com/xxiron/model-cutover/internal/accept"
	"github.com/xxiron/model-cutover/internal/clock"
	"github.com/xxiron/model-cutover/internal/identity"
	"github.com/xxiron/model-cutover/internal/traffic"
	"github.com/xxiron/model-cutover/internal/workload"
)

// recordingVerifier 记录每次验收调用的目标与配置，用于核对 Observe 验收了哪个版本。
type recordingVerifier struct {
	mutex   sync.Mutex
	targets []accept.Target
	configs []accept.Config
	verdict accept.Verdict
}

func (v *recordingVerifier) Verify(_ context.Context, target accept.Target, config accept.Config) accept.Verdict {
	v.mutex.Lock()
	defer v.mutex.Unlock()
	v.targets = append(v.targets, target)
	v.configs = append(v.configs, config)
	return v.verdict
}

// buildManagedDeploymentWithReadyPod 构造一套完整归属链（CR -> Deployment -> ReplicaSet -> Ready Pod）。
func buildManagedDeploymentWithReadyPod(
	t *testing.T,
	cr *v1alpha1.ModelCutover,
	target v1alpha1.TargetRecord,
	podIP string,
) (*appsv1.Deployment, *appsv1.ReplicaSet, *corev1.Pod) {
	t.Helper()
	podTemplate, err := v1alpha1.PodTemplateSpecOf(target.Template)
	if err != nil {
		t.Fatalf("反序列化目标模板失败: %v", err)
	}
	deployment := workload.Build(workload.Request{
		CRName:         cr.Name,
		Namespace:      cr.Namespace,
		OwnerUID:       cr.UID,
		OperationID:    "op-1",
		Release:        target.Release,
		RevisionDigest: target.Revision,
		TemplateHash:   target.TemplateHash,
		Replicas:       1,
		PodTemplate:    podTemplate,
	})
	deployment.UID = types.UID("uid-deploy-" + target.Release)
	deployment.Generation = 1
	deployment.Status.ObservedGeneration = 1
	deployment.Status.ReadyReplicas = 1

	isController := true
	replicaSet := &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      deployment.Name + "-rs",
			Namespace: cr.Namespace,
			UID:       types.UID("uid-rs-" + target.Release),
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: appsv1.SchemeGroupVersion.String(),
				Kind:       "Deployment",
				Name:       deployment.Name,
				UID:        deployment.UID,
				Controller: &isController,
			}},
		},
	}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      deployment.Name + "-pod-0",
			Namespace: cr.Namespace,
			UID:       types.UID("uid-pod-" + target.Release),
			Labels:    v1alpha1.ReleaseSelector(cr.Name, target.Release),
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: appsv1.SchemeGroupVersion.String(),
				Kind:       "ReplicaSet",
				Name:       replicaSet.Name,
				UID:        replicaSet.UID,
				Controller: &isController,
			}},
		},
		Status: corev1.PodStatus{
			PodIP: podIP,
			Conditions: []corev1.PodCondition{{
				Type:   corev1.PodReady,
				Status: corev1.ConditionTrue,
			}},
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:        "engine",
				ContainerID: "containerd://1",
			}},
		},
	}
	return deployment, replicaSet, pod
}

// TestObserveUsesFrozenOperationTargetWhenSpecChangesMidRollout 验证发布期间修改 spec 时仍验收冻结目标与冻结 runtime。
func TestObserveUsesFrozenOperationTargetWhenSpecChangesMidRollout(t *testing.T) {
	cr := testCR()
	frozenTemplate, frozenIdentity, err := identity.EffectiveTemplate(&cr.Spec)
	if err != nil {
		t.Fatalf("计算冻结模板失败: %v", err)
	}
	frozenTarget, err := targetRecordOf(frozenTemplate, frozenIdentity, cr)
	if err != nil {
		t.Fatalf("构造冻结目标失败: %v", err)
	}
	cr.Status.Operation = inFlightOperation(Snapshot{Now: testNow(), CR: cr, Target: frozenTarget}, v1alpha1.UpdateStrategySurge)

	// 模拟发布进行中用户把 spec 改成了另一套权重与另一个模型名。
	cr.Spec.Revision = "sha256:9999999999999999999999999999999999999999999999999999999999999999"
	cr.Spec.Runtime.Model = "edited-mid-rollout-model"

	deployment, replicaSet, pod := buildManagedDeploymentWithReadyPod(t, cr, frozenTarget, "10.0.0.25")
	fakeClient := fake.NewClientBuilder().
		WithScheme(newTestScheme()).
		WithObjects(cr, deployment, replicaSet, pod).
		Build()

	fakeClock := clock.NewFake(testNow())
	verifier := &recordingVerifier{verdict: accept.Verdict{Accepted: true, Model: "demo-model"}}
	workloadManager := &workload.Manager{Client: fakeClient, Reader: fakeClient}
	trafficManager := &traffic.Manager{Client: fakeClient, Clock: fakeClock}
	observer := NewObserver(fakeClient, workloadManager, trafficManager, verifier, fakeClock)

	snapshot, err := observer.Observe(context.Background(), cr)
	if err != nil {
		t.Fatalf("Observe 失败: %v", err)
	}
	if !snapshot.TargetAcceptance.Complete {
		t.Fatalf("冻结目标的就绪 Pod 应完成验收，实际 %+v", snapshot.TargetAcceptance)
	}
	if len(verifier.configs) != 1 || verifier.configs[0].Model != "demo-model" {
		t.Fatalf("验收必须使用冻结快照里的 model=demo-model，实际 %+v", verifier.configs)
	}
}

// TestObserveSkipsAcceptanceInSteadyState 验证无进行中操作时不对稳态副本重复发生成请求。
func TestObserveSkipsAcceptanceInSteadyState(t *testing.T) {
	cr := testCR()
	stableTemplate, stableIdentity, err := identity.EffectiveTemplate(&cr.Spec)
	if err != nil {
		t.Fatalf("计算稳定模板失败: %v", err)
	}
	stableTarget, err := targetRecordOf(stableTemplate, stableIdentity, cr)
	if err != nil {
		t.Fatalf("构造稳定目标失败: %v", err)
	}
	cr.Status.Stable = &v1alpha1.StableRecord{Target: stableTarget, Replicas: 1}

	deployment, replicaSet, pod := buildManagedDeploymentWithReadyPod(t, cr, stableTarget, "10.0.0.30")
	fakeClient := fake.NewClientBuilder().
		WithScheme(newTestScheme()).
		WithObjects(cr, deployment, replicaSet, pod).
		Build()

	fakeClock := clock.NewFake(testNow())
	verifier := &recordingVerifier{verdict: accept.Verdict{Accepted: true}}
	workloadManager := &workload.Manager{Client: fakeClient, Reader: fakeClient}
	trafficManager := &traffic.Manager{Client: fakeClient, Clock: fakeClock}
	observer := NewObserver(fakeClient, workloadManager, trafficManager, verifier, fakeClock)

	if _, err := observer.Observe(context.Background(), cr); err != nil {
		t.Fatalf("Observe 失败: %v", err)
	}
	if len(verifier.targets) != 0 {
		t.Fatalf("稳态无操作时不应发起验收请求，实际调用 %d 次", len(verifier.targets))
	}
}

// TestObservePruneIsolatesMultipleCRs 验证共享 Observer 清理一个 CR 的缓存时不会误删其他 CR 的验收证据。
func TestObservePruneIsolatesMultipleCRs(t *testing.T) {
	crA := testCR()
	crA.Name = "model-a"
	crA.UID = types.UID("uid-cr-a")
	templateA, idA, err := identity.EffectiveTemplate(&crA.Spec)
	if err != nil {
		t.Fatalf("计算模板 A 失败: %v", err)
	}
	targetA, err := targetRecordOf(templateA, idA, crA)
	if err != nil {
		t.Fatalf("构造目标 A 失败: %v", err)
	}
	crA.Status.Operation = inFlightOperation(Snapshot{Now: testNow(), CR: crA, Target: targetA}, v1alpha1.UpdateStrategySurge)
	deployA, rsA, podA := buildManagedDeploymentWithReadyPod(t, crA, targetA, "10.0.0.11")
	deployA.UID = types.UID("uid-deploy-a")
	rsA.UID = types.UID("uid-rs-a")
	rsA.OwnerReferences[0].UID = deployA.UID
	podA.UID = types.UID("uid-pod-a")
	podA.OwnerReferences[0].UID = rsA.UID

	crB := testCR()
	crB.Name = "model-b"
	crB.UID = types.UID("uid-cr-b")
	crB.Spec.Revision = "sha256:8888888888888888888888888888888888888888888888888888888888888888"

	fakeClient := fake.NewClientBuilder().
		WithScheme(newTestScheme()).
		WithObjects(crA, deployA, rsA, podA, crB).
		Build()

	fakeClock := clock.NewFake(testNow())
	verifier := &recordingVerifier{verdict: accept.Verdict{Accepted: true, Model: "demo-model"}}
	workloadManager := &workload.Manager{Client: fakeClient, Reader: fakeClient}
	trafficManager := &traffic.Manager{Client: fakeClient, Clock: fakeClock}
	observer := NewObserver(fakeClient, workloadManager, trafficManager, verifier, fakeClock)

	if _, err := observer.Observe(context.Background(), crA); err != nil {
		t.Fatalf("首次 Observe A 失败: %v", err)
	}
	if _, err := observer.Observe(context.Background(), crB); err != nil {
		t.Fatalf("Observe B 失败: %v", err)
	}
	if _, err := observer.Observe(context.Background(), crA); err != nil {
		t.Fatalf("二次 Observe A 失败: %v", err)
	}
	if len(verifier.targets) != 1 {
		t.Fatalf("CR B 的 prune 不应清空 CR A 的验收缓存，期望只验收 1 次，实际 %d 次", len(verifier.targets))
	}
}
