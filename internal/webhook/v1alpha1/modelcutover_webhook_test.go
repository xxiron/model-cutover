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
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	modelcutoverv1alpha1 "github.com/xxiron/model-cutover/api/v1alpha1"
)

// testRevision 是合法的权重摘要。
const testRevision = "sha256:3f9a1c0d8b2e4f60718293a4b5c6d7e8f90a1b2c3d4e5f60718293a4b5c6d7e8"

// testSpec 返回一份能通过校验的 spec。
func testSpec() *modelcutoverv1alpha1.ModelCutoverSpec {
	probe := &corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{
			HTTPGet: &corev1.HTTPGetAction{
				Path: "/v1/models",
				Port: intstr.FromString(modelcutoverv1alpha1.ServingPortName),
			},
		},
	}
	template := &corev1.PodTemplateSpec{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name:  "engine",
				Image: "example/engine:1",
				Ports: []corev1.ContainerPort{{
					Name:          modelcutoverv1alpha1.ServingPortName,
					ContainerPort: 8000,
				}},
				StartupProbe:   probe,
				ReadinessProbe: probe.DeepCopy(),
			}},
		},
	}
	raw, err := modelcutoverv1alpha1.RawPodTemplateSpec(template)
	if err != nil {
		panic(err)
	}
	return &modelcutoverv1alpha1.ModelCutoverSpec{
		Revision:    testRevision,
		Template:    *raw,
		Replicas:    1,
		ServicePort: 8000,
		Runtime: modelcutoverv1alpha1.RuntimeSpec{
			Protocol: modelcutoverv1alpha1.ProtocolOpenAI,
			Path:     modelcutoverv1alpha1.InferencePathChatCompletions,
			Port:     8000,
		},
	}
}

// TestValidatorAcceptsValidSpec 验证合法 spec 通过。
func TestValidatorAcceptsValidSpec(t *testing.T) {
	validator := &ModelCutoverValidator{}
	cr := &modelcutoverv1alpha1.ModelCutover{
		ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "default"},
		Spec:       *testSpec(),
	}
	if _, err := validator.ValidateCreate(context.Background(), cr); err != nil {
		t.Fatalf("合法 spec 不应被拒: %v", err)
	}
}

// TestValidatorRejectsInvalidSpec 覆盖各类明确错误。
func TestValidatorRejectsInvalidSpec(t *testing.T) {
	testCases := []struct {
		name      string
		mutate    func(*modelcutoverv1alpha1.ModelCutoverSpec)
		wantWords string
	}{
		{
			name:      "revision 是 tag",
			mutate:    func(spec *modelcutoverv1alpha1.ModelCutoverSpec) { spec.Revision = "v1.0" },
			wantWords: "digest",
		},
		{
			name:      "replicas 为 0",
			mutate:    func(spec *modelcutoverv1alpha1.ModelCutoverSpec) { spec.Replicas = 0 },
			wantWords: "replicas",
		},
		{
			name: "缺少命名端口",
			mutate: func(spec *modelcutoverv1alpha1.ModelCutoverSpec) {
				template, _ := spec.PodTemplate()
				template.Spec.Containers[0].Ports[0].Name = "serving"
				raw, _ := modelcutoverv1alpha1.RawPodTemplateSpec(template)
				spec.Template = *raw
			},
			wantWords: "http",
		},
		{
			name: "端口与 runtime 不一致",
			mutate: func(spec *modelcutoverv1alpha1.ModelCutoverSpec) {
				spec.Runtime.Port = 9000
			},
			wantWords: "不一致",
		},
		{
			name: "缺少 startupProbe",
			mutate: func(spec *modelcutoverv1alpha1.ModelCutoverSpec) {
				template, _ := spec.PodTemplate()
				template.Spec.Containers[0].StartupProbe = nil
				raw, _ := modelcutoverv1alpha1.RawPodTemplateSpec(template)
				spec.Template = *raw
			},
			wantWords: "startupProbe",
		},
		{
			name: "缺少 readinessProbe",
			mutate: func(spec *modelcutoverv1alpha1.ModelCutoverSpec) {
				template, _ := spec.PodTemplate()
				template.Spec.Containers[0].ReadinessProbe = nil
				raw, _ := modelcutoverv1alpha1.RawPodTemplateSpec(template)
				spec.Template = *raw
			},
			wantWords: "readinessProbe",
		},
		{
			name: "共享 GPU 未接受风险",
			mutate: func(spec *modelcutoverv1alpha1.ModelCutoverSpec) {
				spec.GPU.Mode = modelcutoverv1alpha1.GPUModeShared
			},
			wantWords: "allowSharedRisk",
		},
		{
			name: "未知更新方式",
			mutate: func(spec *modelcutoverv1alpha1.ModelCutoverSpec) {
				spec.UpdateStrategy = "BlueGreen"
			},
			wantWords: "updateStrategy",
		},
		{
			name: "指定 nodeName",
			mutate: func(spec *modelcutoverv1alpha1.ModelCutoverSpec) {
				template, _ := spec.PodTemplate()
				template.Spec.NodeName = "node-a"
				raw, _ := modelcutoverv1alpha1.RawPodTemplateSpec(template)
				spec.Template = *raw
			},
			wantWords: "nodeName",
		},
		{
			name: "非法推理路径",
			mutate: func(spec *modelcutoverv1alpha1.ModelCutoverSpec) {
				spec.Runtime.Path = "/v1/invalid"
			},
			wantWords: "spec.runtime.path",
		},
		{
			name: "负数传播等待",
			mutate: func(spec *modelcutoverv1alpha1.ModelCutoverSpec) {
				spec.TimeBudget.PropagationSeconds = new(int32(-1))
			},
			wantWords: "propagationSeconds",
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			spec := testSpec()
			testCase.mutate(spec)
			cr := &modelcutoverv1alpha1.ModelCutover{
				ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "default"},
				Spec:       *spec,
			}

			_, err := (&ModelCutoverValidator{}).ValidateCreate(context.Background(), cr)
			if err == nil {
				t.Fatalf("期望被拒，实际通过")
			}
			if !strings.Contains(err.Error(), testCase.wantWords) {
				t.Fatalf("错误信息应包含 %q，实际 %q", testCase.wantWords, err.Error())
			}
		})
	}
}

// TestValidatorAcceptsSharedRisk 验证显式接受共享风险后放行。
func TestValidatorAcceptsSharedRisk(t *testing.T) {
	spec := testSpec()
	spec.GPU.Mode = modelcutoverv1alpha1.GPUModeShared
	spec.GPU.AllowSharedRisk = true

	cr := &modelcutoverv1alpha1.ModelCutover{
		ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "default"},
		Spec:       *spec,
	}
	if _, err := (&ModelCutoverValidator{}).ValidateCreate(context.Background(), cr); err != nil {
		t.Fatalf("显式接受共享风险后应放行: %v", err)
	}
}
