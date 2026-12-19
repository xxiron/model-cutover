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
	"encoding/json"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// spec.template 与 status 里保存的模板快照都是 runtime.RawExtension，不是 PodTemplateSpec。
// 换成后者会让 controller-gen 把整个 PodSpec schema 展开进 CRD（近 2MB）。
// 代价是每次读模板都要反序列化一次，所以解析结果应当缓存。

// PodTemplateSpecOf 把 RawExtension 反序列化成 PodTemplateSpec。
func PodTemplateSpecOf(raw *runtime.RawExtension) (*corev1.PodTemplateSpec, error) {
	if raw == nil || len(raw.Raw) == 0 {
		return nil, nil
	}
	template := &corev1.PodTemplateSpec{}
	if err := json.Unmarshal(raw.Raw, template); err != nil {
		return nil, err
	}
	return template, nil
}

// RawPodTemplateSpec 把 PodTemplateSpec 序列化成 RawExtension。
func RawPodTemplateSpec(template *corev1.PodTemplateSpec) (*runtime.RawExtension, error) {
	if template == nil {
		return nil, nil
	}
	encoded, err := json.Marshal(template)
	if err != nil {
		return nil, err
	}
	return &runtime.RawExtension{Raw: encoded}, nil
}

// PodTemplate 取 spec.template 的 PodTemplateSpec 形式。
func (s *ModelCutoverSpec) PodTemplate() (*corev1.PodTemplateSpec, error) {
	return PodTemplateSpecOf(&s.Template)
}

// ServingPort 返回模板里名为 http 的容器端口。
//
// 命名端口是 Service targetPort 与各版本运行端口之间的唯一契约：
// 找到它就说明模板声明了稳定入口指向的端口。
func ServingPort(template *corev1.PodTemplateSpec) (int32, bool) {
	if template == nil {
		return 0, false
	}
	for i := range template.Spec.Containers {
		for _, port := range template.Spec.Containers[i].Ports {
			if port.Name == ServingPortName && port.ContainerPort > 0 {
				return port.ContainerPort, true
			}
		}
	}
	return 0, false
}

// ValidateServingContract 校验模板与稳定入口的契约。
//
// webhook 与控制器共用这一份判定：即便 webhook 被关掉，控制器也必须能自己发现
// 「模板没有命名端口 / 端口与 runtime.port 不一致」，否则切流之后端点必然落空。
func ValidateServingContract(template *corev1.PodTemplateSpec, runtimeSpec RuntimeSpec) error {
	servingPort, ok := ServingPort(template)
	if !ok {
		return fmt.Errorf("模板里没有名为 %q 的容器端口；Service 的 targetPort 依赖这个命名端口",
			ServingPortName)
	}
	if want := runtimeSpec.PortOrDefault(); servingPort != want {
		return fmt.Errorf("模板里名为 %q 的端口是 %d，与 runtime.port %d 不一致",
			ServingPortName, servingPort, want)
	}
	return nil
}
