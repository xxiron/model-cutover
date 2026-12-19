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

// Package workload 管理「每个 release 一个 Deployment」的受管约定。
//
// 控制器决定版本切换与各 release 的副本数，Deployment 管理同版本副本，
// kubelet 管理原生探针与容器重启。控制器不再直接创建或删除 Pod。
package workload

import (
	"context"
	"errors"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/xxiron/model-cutover/api/v1alpha1"
	"github.com/xxiron/model-cutover/internal/identity"
	"github.com/xxiron/model-cutover/internal/ownerref"
)

// deploymentProgressDeadlineSeconds 交给 Deployment 自身的进展超时。
// 它是 workload 的实现细节，不属于 CRD 契约，所以不放进 API 包。
const deploymentProgressDeadlineSeconds int32 = 600

// 错误分类。
var (
	// ErrOwnershipConflict 表示同名 Deployment 存在但不归本 CR 管理。
	ErrOwnershipConflict = errors.New("workload: Deployment 已存在且不归本 ModelCutover 管理")
	// ErrContentDrift 表示受管 Deployment 的运行内容与 release 身份不符。
	ErrContentDrift = errors.New("workload: Deployment 的运行内容与 release 身份不符")
)

// Request 是创建一个 release Deployment 所需的全部事实。
type Request struct {
	// CRName、Namespace、OwnerUID 决定归属。
	CRName    string
	Namespace string
	OwnerUID  types.UID
	// OperationID 写进注解，便于把残留对象归因到具体操作。恢复重建时为空。
	OperationID string
	// Release、RevisionDigest、TemplateHash 是四类标识中的三个。
	Release        string
	RevisionDigest string
	TemplateHash   string
	// Replicas 是冻结的目标规模。
	Replicas int32
	// PodTemplate 是已注入运行元数据的有效模板。
	PodTemplate *corev1.PodTemplateSpec
}

// Manager 是受管 Deployment 的唯一操作入口。
type Manager struct {
	Client client.Client
	// Reader 用于按名字直读 ReplicaSet。
	//
	// 不走 Client 的缓存：缓存会为全集群 ReplicaSet 建 informer，而这里只是为了核对
	// Pod → ReplicaSet → Deployment 的归属链。为 nil 时退回 Client（单测的 fake client
	// 没有缓存，行为等价）。
	Reader client.Reader
}

// reader 返回直读用的 client。
func (m *Manager) reader() client.Reader {
	if m.Reader != nil {
		return m.Reader
	}
	return m.Client
}

// DeploymentName 返回 release 对应的 Deployment 名。
//
// 用 CR 名加 release 后缀：同名 CR 重建时 UID 变化，归属校验能挡住接管旧对象。
func DeploymentName(crName, release string) string {
	return fmt.Sprintf("%s-%s", crName, release)
}

// Ensure 确认目标 release 的 Deployment 存在且内容身份相符。
//
// 不存在则创建；存在则核对归属、模板哈希与标签。已经存在但内容不符时返回
// ErrContentDrift，由调用方阻断切流与提交，而不是静默覆盖用户或他人改过的对象。
func (m *Manager) Ensure(ctx context.Context, request Request) (*appsv1.Deployment, error) {
	if request.PodTemplate == nil {
		return nil, errors.New("workload: Ensure 收到 nil PodTemplate")
	}

	key := types.NamespacedName{
		Namespace: request.Namespace,
		Name:      DeploymentName(request.CRName, request.Release),
	}
	existing := &appsv1.Deployment{}
	err := m.Client.Get(ctx, key, existing)
	if apierrors.IsNotFound(err) {
		created := Build(request)
		if createErr := m.Client.Create(ctx, created); createErr != nil {
			return nil, fmt.Errorf("workload: 创建 Deployment %s 失败: %w", key, createErr)
		}
		return created, nil
	}
	if err != nil {
		return nil, fmt.Errorf("workload: 读取 Deployment %s 失败: %w", key, err)
	}

	if !ownerref.ControlledBy(existing.OwnerReferences, request.OwnerUID) {
		return nil, fmt.Errorf("%w: %s", ErrOwnershipConflict, key)
	}
	if err := verifyContent(existing, request); err != nil {
		return nil, err
	}
	return existing, nil
}

// Get 读取指定 release 的 Deployment；不存在时返回 nil。
func (m *Manager) Get(ctx context.Context, namespace, crName, release string) (*appsv1.Deployment, error) {
	deployment := &appsv1.Deployment{}
	key := types.NamespacedName{Namespace: namespace, Name: DeploymentName(crName, release)}
	if err := m.Client.Get(ctx, key, deployment); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("workload: 读取 Deployment %s 失败: %w", key, err)
	}
	return deployment, nil
}

// List 列出本 CR 管理的全部 Deployment，按受管标签过滤，再由调用方核对归属。
func (m *Manager) List(ctx context.Context, namespace, crName string) ([]appsv1.Deployment, error) {
	list := &appsv1.DeploymentList{}
	selector := client.MatchingLabels{v1alpha1.LabelName: crName}
	if err := m.Client.List(ctx, list, client.InNamespace(namespace), selector); err != nil {
		return nil, fmt.Errorf("workload: 列出 %q 的 Deployment 失败: %w", crName, err)
	}
	return list.Items, nil
}

// Scale 把 Deployment 的副本数设为目标值；已经一致时不写 apiserver。
func (m *Manager) Scale(ctx context.Context, deployment *appsv1.Deployment, replicas int32) error {
	if deployment == nil {
		return errors.New("workload: Scale 收到 nil Deployment")
	}
	if deployment.Spec.Replicas != nil && *deployment.Spec.Replicas == replicas {
		return nil
	}
	updated := deployment.DeepCopy()
	updated.Spec.Replicas = &replicas
	if err := m.Client.Update(ctx, updated); err != nil {
		return fmt.Errorf("workload: 调整 Deployment %s 副本到 %d 失败: %w",
			client.ObjectKeyFromObject(deployment), replicas, err)
	}
	return nil
}

// Delete 删除一个已经归零的 Deployment。
func (m *Manager) Delete(ctx context.Context, deployment *appsv1.Deployment) error {
	if deployment == nil {
		return nil
	}
	if err := m.Client.Delete(ctx, deployment); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("workload: 删除 Deployment %s 失败: %w", client.ObjectKeyFromObject(deployment), err)
	}
	return nil
}

// Pod 是受管 Pod 的观察结果。
type Pod struct {
	Name         string
	UID          types.UID
	PodIP        string
	Ready        bool
	Terminating  bool
	RestartCount int32
	ContainerID  string
}

// PodsFor 返回某个 Deployment 真正拥有的 Pod。
//
// 归属沿 Pod → ReplicaSet → Deployment 的 UID 链核对，不能只看标签或名字：
// 标签可被用户改，名字可被复用。链上任一环对不上就丢弃该 Pod。
func (m *Manager) PodsFor(ctx context.Context, deployment *appsv1.Deployment) ([]Pod, error) {
	if deployment == nil {
		return nil, nil
	}

	podList := &corev1.PodList{}
	podLabels := v1alpha1.ReleaseSelector(
		deployment.Labels[v1alpha1.LabelName],
		deployment.Labels[v1alpha1.LabelRelease],
	)
	if err := m.Client.List(
		ctx,
		podList,
		client.InNamespace(deployment.Namespace),
		client.MatchingLabels(podLabels),
	); err != nil {
		return nil, fmt.Errorf("workload: 列出 Deployment %s 的 Pod 失败: %w",
			client.ObjectKeyFromObject(deployment), err)
	}

	// 一个 Deployment 通常只对应一个 ReplicaSet 的 Pod；按需缓存 RS 查询。
	replicaSetCache := map[string]*appsv1.ReplicaSet{}
	pods := make([]Pod, 0, len(podList.Items))
	for i := range podList.Items {
		pod := &podList.Items[i]
		if !hasManagedLabels(pod, deployment) {
			continue
		}
		if !m.ownedByDeployment(ctx, pod, deployment, replicaSetCache) {
			continue
		}
		pods = append(pods, observePod(pod))
	}
	return pods, nil
}

// ownedByDeployment 核对 Pod → ReplicaSet → Deployment 的 UID 链。
func (m *Manager) ownedByDeployment(
	ctx context.Context,
	pod *corev1.Pod,
	deployment *appsv1.Deployment,
	cache map[string]*appsv1.ReplicaSet,
) bool {
	owner := metav1.GetControllerOf(pod)
	if owner == nil || owner.Kind != "ReplicaSet" {
		return false
	}

	replicaSet, ok := cache[owner.Name]
	if !ok {
		loaded := &appsv1.ReplicaSet{}
		key := types.NamespacedName{Namespace: pod.Namespace, Name: owner.Name}
		if err := m.reader().Get(ctx, key, loaded); err != nil {
			return false
		}
		replicaSet = loaded
		cache[owner.Name] = loaded
	}

	if replicaSet.UID != owner.UID {
		return false
	}
	deploymentOwner := metav1.GetControllerOf(replicaSet)
	return deploymentOwner != nil &&
		deploymentOwner.Kind == "Deployment" &&
		deploymentOwner.UID == deployment.UID
}

// Build 构造一个 release Deployment。
//
// selector 在一个 release 内固定：权重、镜像、参数或 runtime 改变时会创建新的 release，
// 因此不需要原地改模板。
func Build(request Request) *appsv1.Deployment {
	replicas := request.Replicas
	progressDeadline := deploymentProgressDeadlineSeconds
	maxUnavailable := intstr.FromInt32(0)
	maxSurge := intstr.FromInt32(1)
	revisionShort := identity.ShortDigest(request.RevisionDigest)

	template := request.PodTemplate.DeepCopy()
	if template.Labels == nil {
		template.Labels = map[string]string{}
	}
	template.Labels[v1alpha1.LabelName] = request.CRName
	template.Labels[v1alpha1.LabelRelease] = request.Release
	template.Labels[v1alpha1.LabelRevision] = revisionShort
	if template.Annotations == nil {
		template.Annotations = map[string]string{}
	}
	template.Annotations[v1alpha1.AnnotationTemplateHash] = request.TemplateHash
	if request.OperationID != "" {
		template.Annotations[v1alpha1.AnnotationOperationID] = request.OperationID
	}

	annotations := map[string]string{
		v1alpha1.AnnotationRevisionDigest: request.RevisionDigest,
		v1alpha1.AnnotationTemplateHash:   request.TemplateHash,
	}
	if request.OperationID != "" {
		annotations[v1alpha1.AnnotationOperationID] = request.OperationID
	}

	isController := true
	blockOwnerDeletion := true

	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      DeploymentName(request.CRName, request.Release),
			Namespace: request.Namespace,
			Labels: map[string]string{
				v1alpha1.LabelName:     request.CRName,
				v1alpha1.LabelRelease:  request.Release,
				v1alpha1.LabelRevision: revisionShort,
			},
			Annotations: annotations,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion:         v1alpha1.GroupVersion.String(),
				Kind:               "ModelCutover",
				Name:               request.CRName,
				UID:                request.OwnerUID,
				Controller:         &isController,
				BlockOwnerDeletion: &blockOwnerDeletion,
			}},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{
				MatchLabels: v1alpha1.ReleaseSelector(request.CRName, request.Release),
			},
			Template: *template,
			Strategy: appsv1.DeploymentStrategy{
				Type: appsv1.RollingUpdateDeploymentStrategyType,
				RollingUpdate: &appsv1.RollingUpdateDeployment{
					MaxUnavailable: &maxUnavailable,
					MaxSurge:       &maxSurge,
				},
			},
			ProgressDeadlineSeconds: &progressDeadline,
		},
	}
}

// verifyContent 核对已存在的 Deployment 是否仍代表同一份内容。
//
// 归属校验只能证明「谁管理对象」，不能证明对象没被改过；这里比受管运行字段的指纹。
func verifyContent(deployment *appsv1.Deployment, request Request) error {
	if deployment.Annotations[v1alpha1.AnnotationTemplateHash] != request.TemplateHash {
		return fmt.Errorf("%w: Deployment %s 的 template-hash 注解与目标不一致",
			ErrContentDrift, deployment.Name)
	}
	if deployment.Labels[v1alpha1.LabelRelease] != request.Release {
		return fmt.Errorf("%w: Deployment %s 的 release 标签与目标不一致",
			ErrContentDrift, deployment.Name)
	}
	if deployment.Spec.Selector == nil ||
		deployment.Spec.Selector.MatchLabels[v1alpha1.LabelRelease] != request.Release {
		return fmt.Errorf("%w: Deployment %s 的 selector 与目标不一致",
			ErrContentDrift, deployment.Name)
	}
	return nil
}

// observePod 把 Pod 转成观察结果。
//
// 未出现 PodReady 条件时按未就绪处理（fail-closed）：刚创建的 Pod 在 kubelet 写入
// PodReady 之前不能提前进入真实生成验收，否则会把启动中的瞬态判成不可达并缓存。
func observePod(pod *corev1.Pod) Pod {
	ready := false
	restartCount := int32(0)
	containerID := ""
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodReady {
			ready = condition.Status == corev1.ConditionTrue
			break
		}
	}
	for _, status := range pod.Status.ContainerStatuses {
		restartCount += status.RestartCount
		if containerID == "" {
			containerID = status.ContainerID
		}
	}
	return Pod{
		Name:         pod.Name,
		UID:          pod.UID,
		PodIP:        pod.Status.PodIP,
		Ready:        ready,
		Terminating:  pod.DeletionTimestamp != nil,
		RestartCount: restartCount,
		ContainerID:  containerID,
	}
}

// hasManagedLabels 确认 Pod 的受管标签与本 Deployment 一致。
func hasManagedLabels(pod *corev1.Pod, deployment *appsv1.Deployment) bool {
	return pod.Labels[v1alpha1.LabelName] == deployment.Labels[v1alpha1.LabelName] &&
		pod.Labels[v1alpha1.LabelRelease] == deployment.Labels[v1alpha1.LabelRelease] &&
		pod.Labels[v1alpha1.LabelRelease] != ""
}
