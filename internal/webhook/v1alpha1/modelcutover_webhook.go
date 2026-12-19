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

// Package v1alpha1 提供 ModelCutover 的准入校验。
//
// 只做「明确错误」的校验：字段格式、模板与稳定入口的契约、共享 GPU 的显式风险许可。
// 不做调度仿真，也不替代 webhook 之外的运行时校验。
package v1alpha1

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	corev1 "k8s.io/api/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	modelcutoverv1alpha1 "github.com/xxiron/model-cutover/api/v1alpha1"
)

// webhookLog 是本包唯一的日志入口。
var webhookLog = logf.Log.WithName("modelcutover-webhook")

// digestPattern 是权重 digest 的合法格式：sha256: 加 64 位小写十六进制。
//
// 只认小写：OCI digest 的规范写法就是小写，大小写混收会让同一份权重出现两种 revision，
// 「是不是同一个模型」的判定会分家。也不接受 tag：tag 会漂移。
var digestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// +kubebuilder:webhook:path=/validate-modelcutover-model-cutover-io-v1alpha1-modelcutover,mutating=false,failurePolicy=fail,sideEffects=None,groups=modelcutover.model-cutover.io,resources=modelcutovers,verbs=create;update,versions=v1alpha1,name=vmodelcutover-v1alpha1.kb.io,admissionReviewVersions=v1

// SetupModelCutoverWebhookWithManager 注册 ModelCutover 的校验 webhook。
func SetupModelCutoverWebhookWithManager(mgr ctrl.Manager) error {
	return ctrl.NewWebhookManagedBy(mgr, &modelcutoverv1alpha1.ModelCutover{}).
		WithValidator(&ModelCutoverValidator{}).
		Complete()
}

// ModelCutoverValidator 校验 ModelCutover 的 spec。
type ModelCutoverValidator struct{}

var _ admission.Validator[*modelcutoverv1alpha1.ModelCutover] = &ModelCutoverValidator{}

// ValidateCreate 实现 admission.Validator。
func (v *ModelCutoverValidator) ValidateCreate(
	_ context.Context,
	modelCutover *modelcutoverv1alpha1.ModelCutover,
) (admission.Warnings, error) {
	webhookLog.V(1).Info("Validated ModelCutover creation", "name", modelCutover.GetName())
	return nil, validateSpec(&modelCutover.Spec)
}

// ValidateUpdate 实现 admission.Validator。
func (v *ModelCutoverValidator) ValidateUpdate(
	_ context.Context,
	_ *modelcutoverv1alpha1.ModelCutover,
	newCutover *modelcutoverv1alpha1.ModelCutover,
) (admission.Warnings, error) {
	webhookLog.V(1).Info("Validated ModelCutover update", "name", newCutover.GetName())
	return nil, validateSpec(&newCutover.Spec)
}

// ValidateDelete 实现 admission.Validator。删除不做拦截。
func (v *ModelCutoverValidator) ValidateDelete(
	_ context.Context,
	_ *modelcutoverv1alpha1.ModelCutover,
) (admission.Warnings, error) {
	return nil, nil
}

// validateSpec 校验 spec 的明确错误。
func validateSpec(spec *modelcutoverv1alpha1.ModelCutoverSpec) error {
	revision := strings.TrimSpace(spec.Revision)
	if revision == "" {
		return fmt.Errorf("spec.revision 必填：需要模型权重的不可变内容摘要")
	}
	if !digestPattern.MatchString(revision) {
		return fmt.Errorf("spec.revision=%q 不是合法的 digest；只接受 sha256:<64 位小写十六进制>，不接受 tag", revision)
	}

	if spec.Replicas < 1 {
		return fmt.Errorf("spec.replicas=%d 必须至少为 1", spec.Replicas)
	}
	if err := validateOptionalPort("spec.servicePort", spec.ServicePort); err != nil {
		return err
	}

	switch spec.StrategyOrDefault() {
	case modelcutoverv1alpha1.UpdateStrategySurge, modelcutoverv1alpha1.UpdateStrategyScaleInFirst:
	default:
		return fmt.Errorf("spec.updateStrategy=%q 只能是 %s 或 %s",
			spec.UpdateStrategy,
			modelcutoverv1alpha1.UpdateStrategySurge,
			modelcutoverv1alpha1.UpdateStrategyScaleInFirst)
	}

	if err := validateRuntime(spec); err != nil {
		return err
	}
	if err := validateGPU(spec); err != nil {
		return err
	}
	if err := validateTimeBudget(spec); err != nil {
		return err
	}
	return validateTemplate(spec)
}

// validateRuntime 校验协议层配置。
func validateRuntime(spec *modelcutoverv1alpha1.ModelCutoverSpec) error {
	protocolName := spec.Runtime.ProtocolOrDefault()
	if protocolName != modelcutoverv1alpha1.ProtocolOpenAI {
		return fmt.Errorf("spec.runtime.protocol=%q 本期只支持 %q", protocolName, modelcutoverv1alpha1.ProtocolOpenAI)
	}

	inferencePath := spec.Runtime.PathOrDefault()
	if inferencePath != modelcutoverv1alpha1.InferencePathChatCompletions &&
		inferencePath != modelcutoverv1alpha1.InferencePathCompletions {
		return fmt.Errorf("spec.runtime.path=%q 只允许 %s 或 %s", inferencePath,
			modelcutoverv1alpha1.InferencePathChatCompletions,
			modelcutoverv1alpha1.InferencePathCompletions)
	}

	return validateOptionalPort("spec.runtime.port", spec.Runtime.Port)
}

// validateOptionalPort 校验可选端口字段：0 表示未显式指定（走默认值），非零必须在 1-65535 之间。
func validateOptionalPort(fieldName string, port int32) error {
	if port != 0 && (port < 1 || port > 65535) {
		return fmt.Errorf("%s=%d 不在 1-65535 之间", fieldName, port)
	}
	return nil
}

// validateGPU 校验 GPU 模式与共享风险许可。
func validateGPU(spec *modelcutoverv1alpha1.ModelCutoverSpec) error {
	mode := spec.GPU.ModeOrDefault()
	switch mode {
	case modelcutoverv1alpha1.GPUModeExclusive, modelcutoverv1alpha1.GPUModeMIG, modelcutoverv1alpha1.GPUModeShared:
	default:
		return fmt.Errorf("spec.gpu.mode=%q 只能是 Exclusive、MIG 或 Shared", spec.GPU.Mode)
	}

	// 普通 time-slicing 没有显存隔离，必须显式接受风险后才能使用。
	if mode == modelcutoverv1alpha1.GPUModeShared && !spec.GPU.AllowSharedRisk {
		return fmt.Errorf("spec.gpu.mode=Shared 需要同时设置 gpu.allowSharedRisk=true：" +
			"共享模式的显存、算力与故障隔离都不保证，Surge 也不保证候选启动不影响旧版")
	}
	return nil
}

// validateTimeBudget 校验时间预算：0 表示未显式指定（走默认值），显式填写不能为负。
func validateTimeBudget(spec *modelcutoverv1alpha1.ModelCutoverSpec) error {
	budget := spec.TimeBudget
	if budget.RolloutSeconds < 0 || budget.RecoverySeconds < 0 || budget.CleanupSeconds < 0 {
		return fmt.Errorf("spec.timeBudget 的三项预算都不能为负")
	}
	if budget.PropagationSeconds < 0 {
		return fmt.Errorf("spec.timeBudget.propagationSeconds 不能为负")
	}
	return nil
}

// validateTemplate 校验模板与稳定入口、原生探针的契约。
func validateTemplate(spec *modelcutoverv1alpha1.ModelCutoverSpec) error {
	template, err := spec.PodTemplate()
	if err != nil {
		return fmt.Errorf("spec.template 不是合法的 PodTemplateSpec: %w", err)
	}
	if template == nil {
		return fmt.Errorf("spec.template 必填")
	}

	if template.Spec.RestartPolicy != "" && template.Spec.RestartPolicy != corev1.RestartPolicyAlways {
		return fmt.Errorf("spec.template.spec.restartPolicy 只能是 Always，当前是 %q",
			template.Spec.RestartPolicy)
	}
	if template.Spec.NodeName != "" {
		return fmt.Errorf("spec.template.spec.nodeName 不能指定：放置由调度器与外部后端决定")
	}

	if err := modelcutoverv1alpha1.ValidateServingContract(template, spec.Runtime); err != nil {
		return fmt.Errorf("spec.template: %w", err)
	}

	servingPort, _ := modelcutoverv1alpha1.ServingPort(template)
	servingContainer := servingContainerOf(template, servingPort)
	if servingContainer == nil {
		return fmt.Errorf("spec.template 里找不到声明了 %q 端口的容器", modelcutoverv1alpha1.ServingPortName)
	}
	// 原生探针是切流后替换实例唯一的接流依据。
	if servingContainer.StartupProbe == nil {
		return fmt.Errorf("容器 %q 缺少 startupProbe：模型加载可能很慢，需要它保护启动阶段",
			servingContainer.Name)
	}
	if servingContainer.ReadinessProbe == nil {
		return fmt.Errorf("容器 %q 缺少 readinessProbe：切流后的替换实例只能凭原生就绪接流",
			servingContainer.Name)
	}
	return nil
}

// servingContainerOf 返回声明了服务端口的容器。
func servingContainerOf(template *corev1.PodTemplateSpec, port int32) *corev1.Container {
	for i := range template.Spec.Containers {
		container := &template.Spec.Containers[i]
		for _, declared := range container.Ports {
			if declared.Name == modelcutoverv1alpha1.ServingPortName && declared.ContainerPort == port {
				return container
			}
		}
	}
	return nil
}
