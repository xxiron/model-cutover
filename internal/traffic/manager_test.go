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

package traffic

import (
	"context"
	"errors"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/xxiron/model-cutover/api/v1alpha1"
)

// testScheme 返回带内置类型与本项目 API 的 scheme。
func testScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatalf("注册内置类型失败: %v", err)
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("注册项目 API 失败: %v", err)
	}
	return scheme
}

// testCR 返回一份最小 CR。
func testCR() *v1alpha1.ModelCutover {
	return &v1alpha1.ModelCutover{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "demo",
			Namespace: "default",
			UID:       types.UID("uid-demo"),
		},
		Spec: v1alpha1.ModelCutoverSpec{ServicePort: 8000},
	}
}

// newManager 构造一个使用 fake client 的 Manager。
func newManager(t *testing.T, objects ...runtime.Object) *Manager {
	t.Helper()
	return &Manager{
		Client: fake.NewClientBuilder().
			WithScheme(testScheme(t)).
			WithRuntimeObjects(objects...).
			Build(),
	}
}

// TestEnsureCreatesStableService 验证首次创建的 Service 不接任何后端。
func TestEnsureCreatesStableService(t *testing.T) {
	manager := newManager(t)
	cr := testCR()

	service, err := manager.Ensure(context.Background(), cr)
	if err != nil {
		t.Fatalf("创建 Service 失败: %v", err)
	}

	if len(service.Spec.Selector) == 0 {
		t.Fatal("不能用空 selector 表达「不接后端」")
	}
	if service.Spec.Selector[v1alpha1.LabelRelease] != ReservedRelease {
		t.Fatalf("初始 selector 应是保留值，实际 %q", service.Spec.Selector[v1alpha1.LabelRelease])
	}
	if len(service.Spec.Ports) != 1 {
		t.Fatalf("期望一个端口，实际 %d", len(service.Spec.Ports))
	}
	if service.Spec.Ports[0].TargetPort.String() != v1alpha1.ServingPortName {
		t.Fatalf("targetPort 应是命名端口 %q，实际 %q",
			v1alpha1.ServingPortName, service.Spec.Ports[0].TargetPort.String())
	}
	if service.Spec.PublishNotReadyAddresses {
		t.Fatal("未就绪的 Pod 不应进端点")
	}
	if err := Validate(service, cr); err != nil {
		t.Fatalf("新建的 Service 必须通过归属与端口校验: %v", err)
	}
}

// TestEnsureRejectsForeignService 验证不接管他人的同名 Service。
func TestEnsureRejectsForeignService(t *testing.T) {
	foreign := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "default"},
	}
	manager := newManager(t, foreign)

	_, err := manager.Ensure(context.Background(), testCR())
	if !errors.Is(err, ErrServiceConflict) {
		t.Fatalf("期望归属冲突，实际 %v", err)
	}
}

// TestEnsureRejectsPortChange 验证端口创建后固定。
func TestEnsureRejectsPortChange(t *testing.T) {
	cr := testCR()
	isController := true
	existing := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "demo",
			Namespace: "default",
			OwnerReferences: []metav1.OwnerReference{{
				UID:        cr.UID,
				Controller: &isController,
			}},
		},
		Spec: corev1.ServiceSpec{
			Selector: v1alpha1.ReleaseSelector(cr.Name, ReservedRelease),
			Ports: []corev1.ServicePort{{
				Name:       v1alpha1.ServingPortName,
				Port:       8000,
				TargetPort: intstr.FromString(v1alpha1.ServingPortName),
			}},
		},
	}
	manager := newManager(t, existing)

	cr.Spec.ServicePort = 9000
	if _, err := manager.Ensure(context.Background(), cr); !errors.Is(err, ErrServicePortChanged) {
		t.Fatalf("期望端口变化被拒，实际 %v", err)
	}
}

// TestSwitchToUpdatesSelectorOnce 验证切流幂等，且返回已持久化的时刻。
func TestSwitchToUpdatesSelectorOnce(t *testing.T) {
	cr := testCR()
	manager := newManager(t)
	if _, err := manager.Ensure(context.Background(), cr); err != nil {
		t.Fatalf("创建 Service 失败: %v", err)
	}

	switchedAt, err := manager.SwitchTo(context.Background(), cr, "release-a", nil)
	if err != nil {
		t.Fatalf("切流失败: %v", err)
	}

	service, err := manager.get(context.Background(), cr)
	if err != nil {
		t.Fatalf("读取 Service 失败: %v", err)
	}
	if CurrentRelease(service) != "release-a" {
		t.Fatalf("入口应指向 release-a，实际 %q", CurrentRelease(service))
	}

	persisted := metav1.NewTime(switchedAt)
	again, err := manager.SwitchTo(context.Background(), cr, "release-a", &persisted)
	if err != nil {
		t.Fatalf("重复切流失败: %v", err)
	}
	if !again.Equal(switchedAt) {
		t.Fatalf("重复切流不应刷新时刻：%s != %s", again, switchedAt)
	}
}

// TestDetachUsesReservedSelector 验证撤路由使用保留 selector。
func TestDetachUsesReservedSelector(t *testing.T) {
	cr := testCR()
	manager := newManager(t)
	if _, err := manager.Ensure(context.Background(), cr); err != nil {
		t.Fatalf("创建 Service 失败: %v", err)
	}
	if _, err := manager.SwitchTo(context.Background(), cr, "release-a", nil); err != nil {
		t.Fatalf("切流失败: %v", err)
	}
	if err := manager.Detach(context.Background(), cr); err != nil {
		t.Fatalf("撤路由失败: %v", err)
	}

	service, err := manager.get(context.Background(), cr)
	if err != nil {
		t.Fatalf("读取 Service 失败: %v", err)
	}
	if CurrentRelease(service) != "" {
		t.Fatalf("撤路由后不应指向任何 release，实际 %q", CurrentRelease(service))
	}
}

// TestCountEndpoints 验证目标端点与非目标端点分别计数。
func TestCountEndpoints(t *testing.T) {
	cr := testCR()
	targetUID := types.UID("uid-target")
	foreignUID := types.UID("uid-foreign")

	slice := &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "demo-abc",
			Namespace: "default",
			Labels:    map[string]string{discoveryv1.LabelServiceName: "demo"},
		},
		AddressType: discoveryv1.AddressTypeIPv4,
		Endpoints: []discoveryv1.Endpoint{{
			Addresses:  []string{"10.0.0.10"},
			Conditions: discoveryv1.EndpointConditions{Ready: new(true)},
			TargetRef:  &corev1.ObjectReference{Kind: "Pod", UID: targetUID},
		}},
	}
	manager := newManager(t, slice)

	targetPods := map[types.UID]struct{}{targetUID: {}}
	counts, err := manager.CountEndpoints(context.Background(), cr, targetPods)
	if err != nil {
		t.Fatalf("统计端点失败: %v", err)
	}
	if counts.TargetEndpoints != 1 || counts.ForeignEndpoints != 0 {
		t.Fatalf("期望目标端点 1、非目标 0，实际 %+v", counts)
	}

	// 混入一个非目标端点后应计入非目标。
	extra := slice.DeepCopy()
	extra.Name = "demo-def"
	extra.ResourceVersion = ""
	extra.UID = ""
	extra.Endpoints = []discoveryv1.Endpoint{{
		Addresses:  []string{"10.0.0.11"},
		Conditions: discoveryv1.EndpointConditions{Ready: new(true)},
		TargetRef:  &corev1.ObjectReference{Kind: "Pod", UID: foreignUID},
	}}
	if err := manager.Client.Create(context.Background(), extra); err != nil {
		t.Fatalf("预置 EndpointSlice 失败: %v", err)
	}

	counts, err = manager.CountEndpoints(context.Background(), cr, targetPods)
	if err != nil {
		t.Fatalf("统计端点失败: %v", err)
	}
	if counts.ForeignEndpoints != 1 {
		t.Fatalf("应识别 1 个非目标端点，实际 %+v", counts)
	}
}

// TestPropagationWait 验证传播等待从持久化时刻起算。
func TestPropagationWait(t *testing.T) {
	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	switchedAt := metav1.NewTime(now.Add(-4 * time.Second))

	if got := PropagationWait(&switchedAt, now, 10*time.Second); got != 6*time.Second {
		t.Fatalf("应还剩 6 秒，实际 %s", got)
	}
	if got := PropagationWait(&switchedAt, now, 3*time.Second); got != 0 {
		t.Fatalf("已经等够时应返回 0，实际 %s", got)
	}
	if got := PropagationWait(nil, now, 10*time.Second); got != 0 {
		t.Fatalf("没有起点时应由调用方处理，这里返回 0，实际 %s", got)
	}
}
