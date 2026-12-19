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

// Package traffic 管理稳定 Service：创建、归属与端口校验、selector 切换、端点计数。
//
// Service 的地址、ClusterIP 与对外端口不随模型版本改变；只有 selector 的 release
// 取值在切流时变化。targetPort 固定使用命名端口 http，因此各版本运行端口可以不同。
package traffic

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/xxiron/model-cutover/api/v1alpha1"
	"github.com/xxiron/model-cutover/internal/clock"
	"github.com/xxiron/model-cutover/internal/ownerref"
)

// ReservedRelease 是不匹配任何受管 Pod 的保留 selector 值。
//
// 首次部署前、以及失败后撤路由时使用它，绝不能用空 Map 表达「不接后端」：
// 空 selector 在 Kubernetes 里是「选中所有 Pod」，语义正好相反。
const ReservedRelease = "reserved-no-release"

// 错误分类。调用方按 errors.Is 分流，不靠字符串匹配。
var (
	// ErrServiceConflict 表示同名 Service 存在但不归本 CR 管理，不能接管。
	ErrServiceConflict = errors.New("traffic: Service 已存在且不归本 ModelCutover 管理")
	// ErrServicePortChanged 表示已存在的 Service 端口与 spec 不一致。
	ErrServicePortChanged = errors.New("traffic: Service 端口与 spec 不一致")
)

// Manager 是稳定 Service 的唯一操作入口。
type Manager struct {
	Client client.Client
	// Clock 是注入的时钟，nil 时用 clock.Real{}。
	Clock clock.Clock
}

// Validate 校验已有 Service 的归属与端口。
//
// Ensure 与 Observe 共用这一份判定：一边用它决定能否继续，一边用它报告阻断原因。
func Validate(service *corev1.Service, cr *v1alpha1.ModelCutover) error {
	if !ownerref.ControlledBy(service.OwnerReferences, cr.UID) {
		return ErrServiceConflict
	}
	return checkServicePort(service, cr.Spec.ServicePortOrDefault())
}

// Ensure 确认稳定 Service 存在并可用：不存在就创建，存在则核对归属与端口。
//
// 它**不改 selector**：selector 只由 SwitchTo 改，这样「入口指向谁」永远只有一条写入路径。
// 返回当前 Service，调用方据此判断入口当前指向哪个 release。
func (m *Manager) Ensure(ctx context.Context, cr *v1alpha1.ModelCutover) (*corev1.Service, error) {
	if cr == nil {
		return nil, errors.New("traffic: Ensure 收到 nil ModelCutover")
	}

	key := serviceKey(cr)
	service := &corev1.Service{}
	err := m.Client.Get(ctx, key, service)
	if apierrors.IsNotFound(err) {
		return m.create(ctx, cr)
	}
	if err != nil {
		return nil, fmt.Errorf("traffic: 读取 Service %s 失败: %w", key, err)
	}

	if err := Validate(service, cr); err != nil {
		return nil, err
	}

	// 空 selector 会被 Kubernetes 解释成「选中全部 Pod」。历史上手写的 Service 可能留下这种值，
	// 这里把它纠正成保留 selector，避免入口误连到无关 Pod。
	if len(service.Spec.Selector) == 0 {
		if err := m.writeSelector(ctx, service, ReservedRelease); err != nil {
			return nil, err
		}
		return m.get(ctx, cr)
	}
	return service, nil
}

// CurrentRelease 返回入口当前指向的 release；保留 selector 或空 selector 返回空串。
func CurrentRelease(service *corev1.Service) string {
	if service == nil {
		return ""
	}
	release := service.Spec.Selector[v1alpha1.LabelRelease]
	if release == ReservedRelease {
		return ""
	}
	return release
}

// SwitchTo 把 selector 切到目标 release，返回切流时刻。
//
// 幂等：selector 已经是目标值时不再写 apiserver，返回调用方已持久化的时刻。
// 每次都整体重写 selector，不保留旧 release 标签，否则两个版本的 Pod 会同时被选中。
func (m *Manager) SwitchTo(
	ctx context.Context,
	cr *v1alpha1.ModelCutover,
	release string,
	persistedSwitchedAt *metav1.Time,
) (time.Time, error) {
	if cr == nil {
		return time.Time{}, errors.New("traffic: SwitchTo 收到 nil ModelCutover")
	}
	if release == "" {
		return time.Time{}, errors.New("traffic: SwitchTo 收到空 release")
	}

	service, err := m.get(ctx, cr)
	if err != nil {
		return time.Time{}, err
	}
	if !ownerref.ControlledBy(service.OwnerReferences, cr.UID) {
		return time.Time{}, ErrServiceConflict
	}

	if maps.Equal(service.Spec.Selector, v1alpha1.ReleaseSelector(cr.Name, release)) {
		if persistedSwitchedAt != nil {
			return persistedSwitchedAt.Time, nil
		}
		return m.now(), nil
	}

	switchedAt := m.now()
	if err := m.writeSelector(ctx, service, release); err != nil {
		return time.Time{}, err
	}
	return switchedAt, nil
}

// Detach 把 selector 撤到保留值，用于失败后没有可信目标的情况。
func (m *Manager) Detach(ctx context.Context, cr *v1alpha1.ModelCutover) error {
	service, err := m.get(ctx, cr)
	if err != nil {
		return err
	}
	if !ownerref.ControlledBy(service.OwnerReferences, cr.UID) {
		return ErrServiceConflict
	}
	if maps.Equal(service.Spec.Selector, v1alpha1.ReleaseSelector(cr.Name, ReservedRelease)) {
		return nil
	}
	return m.writeSelector(ctx, service, ReservedRelease)
}

// EndpointCounts 是稳定 Service 当前接流端点的计数。
type EndpointCounts struct {
	// TargetEndpoints 是 ready、未终止且指向目标 Pod 的 IPv4 端点数。
	TargetEndpoints int
	// ForeignEndpoints 是 ready、未终止但不属于目标 Pod 的端点数。
	ForeignEndpoints int
}

// CountEndpoints 统计属于该 Service 的 EndpointSlice 中正在接流的端点。
//
// 只统计 ready 且未终止的 IPv4 端点：终止中的实例仍可能被少量请求打中，
// 按它算「已切换」会把部分成功误报成完成。
func (m *Manager) CountEndpoints(
	ctx context.Context,
	cr *v1alpha1.ModelCutover,
	targetPodUIDs map[types.UID]struct{},
) (EndpointCounts, error) {
	if cr == nil {
		return EndpointCounts{}, errors.New("traffic: CountEndpoints 收到 nil ModelCutover")
	}

	slices := &discoveryv1.EndpointSliceList{}
	if err := m.Client.List(
		ctx,
		slices,
		client.InNamespace(cr.Namespace),
		client.MatchingLabels{discoveryv1.LabelServiceName: cr.Name},
	); err != nil {
		return EndpointCounts{}, fmt.Errorf("traffic: 列出 Service %q 的 EndpointSlice 失败: %w", cr.Name, err)
	}

	counts := EndpointCounts{}
	for i := range slices.Items {
		for _, endpoint := range slices.Items[i].Endpoints {
			if !endpointServing(endpoint) || !endpointHasIPv4(endpoint) {
				continue
			}
			if endpointBelongsToTarget(endpoint, targetPodUIDs) {
				counts.TargetEndpoints++
				continue
			}
			counts.ForeignEndpoints++
		}
	}
	return counts, nil
}

// PropagationWait 返回还需要等待的传播时间。
//
// 起点是持久化的切流时刻，不是内存时间：控制器重启后仍然从同一个起点继续等。
func PropagationWait(switchedAt *metav1.Time, now time.Time, delay time.Duration) time.Duration {
	if delay <= 0 || switchedAt == nil {
		return 0
	}
	elapsed := now.Sub(switchedAt.Time)
	if elapsed >= delay {
		return 0
	}
	return delay - elapsed
}

// get 读取当前稳定 Service。
func (m *Manager) get(ctx context.Context, cr *v1alpha1.ModelCutover) (*corev1.Service, error) {
	service := &corev1.Service{}
	if err := m.Client.Get(ctx, serviceKey(cr), service); err != nil {
		return nil, fmt.Errorf("traffic: 读取 Service %s 失败: %w", serviceKey(cr), err)
	}
	return service, nil
}

// create 造一个归本 CR 管理的稳定 Service。
func (m *Manager) create(ctx context.Context, cr *v1alpha1.ModelCutover) (*corev1.Service, error) {
	isController := true
	blockOwnerDeletion := true

	service := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      cr.Name,
			Namespace: cr.Namespace,
			// 受管标签让 `kubectl get svc -l model-cutover/name=<cr>` 能一起看到入口。
			Labels: map[string]string{v1alpha1.LabelName: cr.Name},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion:         v1alpha1.GroupVersion.String(),
				Kind:               "ModelCutover",
				Name:               cr.Name,
				UID:                cr.UID,
				Controller:         &isController,
				BlockOwnerDeletion: &blockOwnerDeletion,
			}},
		},
		Spec: corev1.ServiceSpec{
			Type: corev1.ServiceTypeClusterIP,
			// 创建时使用保留 selector：候选验收通过前不能接流。
			Selector: v1alpha1.ReleaseSelector(cr.Name, ReservedRelease),
			Ports: []corev1.ServicePort{{
				Name:       v1alpha1.ServingPortName,
				Protocol:   corev1.ProtocolTCP,
				Port:       cr.Spec.ServicePortOrDefault(),
				TargetPort: intstr.FromString(v1alpha1.ServingPortName),
			}},
			// 未就绪的 Pod 不进端点：验收与端点确认才有意义。
			PublishNotReadyAddresses: false,
		},
	}

	if err := m.Client.Create(ctx, service); err != nil {
		return nil, fmt.Errorf("traffic: 创建 Service %s 失败: %w", serviceKey(cr), err)
	}
	return service, nil
}

// writeSelector 重写 Service 的 selector；只改 selector，端口等字段保持原样。
func (m *Manager) writeSelector(ctx context.Context, service *corev1.Service, release string) error {
	updated := service.DeepCopy()
	updated.Spec.Selector = v1alpha1.ReleaseSelector(service.Name, release)
	if err := m.Client.Update(ctx, updated); err != nil {
		return fmt.Errorf("traffic: 更新 Service %s 的 selector 失败: %w",
			types.NamespacedName{Namespace: service.Namespace, Name: service.Name}, err)
	}
	return nil
}

// checkServicePort 校验已有 Service 的端口与 spec 一致。
//
// 端口创建后固定：换端口等于换访问地址，必须由用户显式重建 Service。
func checkServicePort(service *corev1.Service, want int32) error {
	for _, port := range service.Spec.Ports {
		if port.Name != v1alpha1.ServingPortName {
			continue
		}
		if port.Port != want {
			return fmt.Errorf("%w: 现有端口 %d，期望 %d", ErrServicePortChanged, port.Port, want)
		}
		if port.TargetPort.String() != v1alpha1.ServingPortName {
			return fmt.Errorf("%w: targetPort 是 %q，期望命名端口 %q",
				ErrServicePortChanged, port.TargetPort.String(), v1alpha1.ServingPortName)
		}
		return nil
	}
	return fmt.Errorf("%w: 缺少名为 %q 的端口", ErrServicePortChanged, v1alpha1.ServingPortName)
}

// endpointServing 判断端点是否 ready 且未终止。
func endpointServing(endpoint discoveryv1.Endpoint) bool {
	if endpoint.Conditions.Terminating != nil && *endpoint.Conditions.Terminating {
		return false
	}
	return endpoint.Conditions.Ready == nil || *endpoint.Conditions.Ready
}

// endpointBelongsToTarget 判断端点是否指向目标 Pod。
func endpointBelongsToTarget(endpoint discoveryv1.Endpoint, targetPodUIDs map[types.UID]struct{}) bool {
	if endpoint.TargetRef == nil || endpoint.TargetRef.Kind != "Pod" {
		return false
	}
	_, ok := targetPodUIDs[endpoint.TargetRef.UID]
	return ok
}

// endpointHasIPv4 判断端点是否带 IPv4 地址。域名地址不计入。
func endpointHasIPv4(endpoint discoveryv1.Endpoint) bool {
	for _, address := range endpoint.Addresses {
		if ip := net.ParseIP(address); ip != nil && ip.To4() != nil {
			return true
		}
	}
	return false
}

// serviceKey 返回稳定 Service 的对象键：与 CR 同名同 namespace。
func serviceKey(cr *v1alpha1.ModelCutover) types.NamespacedName {
	return types.NamespacedName{Namespace: cr.Namespace, Name: cr.Name}
}

// now 返回注入的时钟，未注入时用 clock.Real{}。
func (m *Manager) now() time.Time {
	if m.Clock != nil {
		return m.Clock.Now()
	}
	return (clock.Real{}).Now()
}
