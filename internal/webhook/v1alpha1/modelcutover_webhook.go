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

package v1alpha1

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/validation/field"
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
	return nil, validateModelCutover(modelCutover)
}

// ValidateUpdate 实现 admission.Validator。
func (v *ModelCutoverValidator) ValidateUpdate(
	_ context.Context,
	_ *modelcutoverv1alpha1.ModelCutover,
	newCutover *modelcutoverv1alpha1.ModelCutover,
) (admission.Warnings, error) {
	webhookLog.V(1).Info("Validated ModelCutover update", "name", newCutover.GetName())
	return nil, validateModelCutover(newCutover)
}

// ValidateDelete 实现 admission.Validator。删除不做拦截。
func (v *ModelCutoverValidator) ValidateDelete(
	_ context.Context,
	_ *modelcutoverv1alpha1.ModelCutover,
) (admission.Warnings, error) {
	return nil, nil
}

// validateModelCutover 聚合校验 spec 的全部明确错误，按 K8s 约定返回 Invalid StatusError。
func validateModelCutover(cr *modelcutoverv1alpha1.ModelCutover) error {
	spec := &cr.Spec
	specPath := field.NewPath("spec")
	var allErrs field.ErrorList

	revision := strings.TrimSpace(spec.Revision)
	switch {
	case revision == "":
		allErrs = append(allErrs, field.Required(specPath.Child("revision"), "需要模型权重的不可变内容摘要"))
	case !digestPattern.MatchString(revision):
		allErrs = append(allErrs, field.Invalid(specPath.Child("revision"), revision,
			"不是合法的 digest；只接受 sha256:<64 位小写十六进制>，不接受 tag"))
	}

	if spec.Replicas < 1 {
		allErrs = append(allErrs, field.Invalid(specPath.Child("replicas"), spec.Replicas, "必须至少为 1"))
	}
	allErrs = append(allErrs, validateOptionalPort(specPath.Child("servicePort"), spec.ServicePort)...)

	switch spec.StrategyOrDefault() {
	case modelcutoverv1alpha1.UpdateStrategySurge, modelcutoverv1alpha1.UpdateStrategyScaleInFirst:
	default:
		allErrs = append(allErrs, field.NotSupported(
			specPath.Child("updateStrategy"),
			spec.UpdateStrategy,
			[]string{
				string(modelcutoverv1alpha1.UpdateStrategySurge),
				string(modelcutoverv1alpha1.UpdateStrategyScaleInFirst),
			},
		))
	}

	allErrs = append(allErrs, validateRuntime(specPath.Child("runtime"), spec)...)
	allErrs = append(allErrs, validateGPU(specPath.Child("gpu"), spec)...)
	allErrs = append(allErrs, validateTimeBudget(specPath.Child("timeBudget"), spec)...)
	allErrs = append(allErrs, validateTemplate(specPath.Child("template"), spec)...)

	if len(allErrs) == 0 {
		return nil
	}
	return apierrors.NewInvalid(
		modelcutoverv1alpha1.GroupVersion.WithKind("ModelCutover").GroupKind(),
		cr.Name,
		allErrs,
	)
}

// validateRuntime 校验协议层配置。
func validateRuntime(path *field.Path, spec *modelcutoverv1alpha1.ModelCutoverSpec) field.ErrorList {
	var allErrs field.ErrorList

	protocolName := spec.Runtime.ProtocolOrDefault()
	if protocolName != modelcutoverv1alpha1.ProtocolOpenAI {
		allErrs = append(allErrs, field.NotSupported(
			path.Child("protocol"), protocolName, []string{modelcutoverv1alpha1.ProtocolOpenAI},
		))
	}

	inferencePath := spec.Runtime.PathOrDefault()
	if inferencePath != modelcutoverv1alpha1.InferencePathChatCompletions &&
		inferencePath != modelcutoverv1alpha1.InferencePathCompletions {
		allErrs = append(allErrs, field.NotSupported(
			path.Child("path"),
			inferencePath,
			[]string{
				modelcutoverv1alpha1.InferencePathChatCompletions,
				modelcutoverv1alpha1.InferencePathCompletions,
			},
		))
	}

	return append(allErrs, validateOptionalPort(path.Child("port"), spec.Runtime.Port)...)
}

// validateOptionalPort 校验可选端口字段：0 表示未显式指定（走默认值），非零必须在 1-65535 之间。
func validateOptionalPort(path *field.Path, port int32) field.ErrorList {
	if port != 0 && (port < 1 || port > 65535) {
		return field.ErrorList{field.Invalid(path, port, "不在 1-65535 之间")}
	}
	return nil
}

// validateGPU 校验 GPU 模式与共享风险许可。
func validateGPU(path *field.Path, spec *modelcutoverv1alpha1.ModelCutoverSpec) field.ErrorList {
	var allErrs field.ErrorList
	mode := spec.GPU.ModeOrDefault()
	switch mode {
	case modelcutoverv1alpha1.GPUModeExclusive, modelcutoverv1alpha1.GPUModeMIG, modelcutoverv1alpha1.GPUModeShared:
	default:
		allErrs = append(allErrs, field.NotSupported(
			path.Child("mode"),
			spec.GPU.Mode,
			[]string{
				string(modelcutoverv1alpha1.GPUModeExclusive),
				string(modelcutoverv1alpha1.GPUModeMIG),
				string(modelcutoverv1alpha1.GPUModeShared),
			},
		))
	}

	// 普通 time-slicing 没有显存隔离，必须显式接受风险后才能使用。
	if mode == modelcutoverv1alpha1.GPUModeShared && !spec.GPU.AllowSharedRisk {
		allErrs = append(allErrs, field.Invalid(
			path.Child("allowSharedRisk"),
			spec.GPU.AllowSharedRisk,
			"gpu.mode=Shared 需要同时设置 gpu.allowSharedRisk=true："+
				"共享模式的显存、算力与故障隔离都不保证，Surge 也不保证候选启动不影响旧版",
		))
	}
	return allErrs
}

// validateTimeBudget 校验时间预算：三项主预算 0 表示未指定（走默认值），显式填写不能为负。
func validateTimeBudget(path *field.Path, spec *modelcutoverv1alpha1.ModelCutoverSpec) field.ErrorList {
	var allErrs field.ErrorList
	budget := spec.TimeBudget
	if budget.RolloutSeconds < 0 {
		allErrs = append(allErrs, field.Invalid(path.Child("rolloutSeconds"), budget.RolloutSeconds, "不能为负"))
	}
	if budget.RecoverySeconds < 0 {
		allErrs = append(allErrs, field.Invalid(path.Child("recoverySeconds"), budget.RecoverySeconds, "不能为负"))
	}
	if budget.CleanupSeconds < 0 {
		allErrs = append(allErrs, field.Invalid(path.Child("cleanupSeconds"), budget.CleanupSeconds, "不能为负"))
	}
	if budget.PropagationSeconds != nil && *budget.PropagationSeconds < 0 {
		allErrs = append(allErrs, field.Invalid(path.Child("propagationSeconds"), *budget.PropagationSeconds, "不能为负"))
	}
	return allErrs
}

// validateTemplate 校验模板与稳定入口、原生探针的契约。
func validateTemplate(path *field.Path, spec *modelcutoverv1alpha1.ModelCutoverSpec) field.ErrorList {
	template, err := spec.PodTemplate()
	if err != nil {
		return field.ErrorList{field.Invalid(path, "<raw>", fmt.Sprintf("不是合法的 PodTemplateSpec: %v", err))}
	}
	if template == nil {
		return field.ErrorList{field.Required(path, "Pod 模板必填")}
	}

	var allErrs field.ErrorList
	podSpecPath := path.Child("spec")
	if template.Spec.RestartPolicy != "" && template.Spec.RestartPolicy != corev1.RestartPolicyAlways {
		allErrs = append(allErrs, field.NotSupported(
			podSpecPath.Child("restartPolicy"),
			template.Spec.RestartPolicy,
			[]string{string(corev1.RestartPolicyAlways)},
		))
	}
	if template.Spec.NodeName != "" {
		allErrs = append(allErrs, field.Forbidden(
			podSpecPath.Child("nodeName"),
			"不能指定：放置由调度器与外部后端决定",
		))
	}

	if err := modelcutoverv1alpha1.ValidateServingContract(template, spec.Runtime); err != nil {
		allErrs = append(allErrs, field.Invalid(path, "", err.Error()))
		return allErrs
	}

	servingPort, _ := modelcutoverv1alpha1.ServingPort(template)
	servingContainer := servingContainerOf(template, servingPort)
	if servingContainer == nil {
		allErrs = append(allErrs, field.Required(
			podSpecPath.Child("containers"),
			fmt.Sprintf("找不到声明了 %q 端口的容器", modelcutoverv1alpha1.ServingPortName),
		))
		return allErrs
	}
	// 原生探针是切流后替换实例唯一的接流依据。
	if servingContainer.StartupProbe == nil {
		allErrs = append(allErrs, field.Required(
			podSpecPath.Child("containers"),
			fmt.Sprintf("容器 %q 缺少 startupProbe：模型加载可能很慢，需要它保护启动阶段", servingContainer.Name),
		))
	}
	if servingContainer.ReadinessProbe == nil {
		allErrs = append(allErrs, field.Required(
			podSpecPath.Child("containers"),
			fmt.Sprintf("容器 %q 缺少 readinessProbe：切流后的替换实例只能凭原生就绪接流", servingContainer.Name),
		))
	}
	return allErrs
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
