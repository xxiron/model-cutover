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

package identity

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/xxiron/model-cutover/api/v1alpha1"
)

// testRevision 是测试用的合法 digest。
const testRevision = "sha256:3f9a1c0d8b2e4f60718293a4b5c6d7e8f90a1b2c3d4e5f60718293a4b5c6d7e8"

// testSpec 返回一份最小 spec。
func testSpec() *v1alpha1.ModelCutoverSpec {
	template := &corev1.PodTemplateSpec{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name:  "engine",
				Image: "example/engine:1",
				Ports: []corev1.ContainerPort{{Name: v1alpha1.ServingPortName, ContainerPort: 8000}},
			}},
		},
	}
	raw, err := v1alpha1.RawPodTemplateSpec(template)
	if err != nil {
		panic(err)
	}
	return &v1alpha1.ModelCutoverSpec{
		Revision: testRevision,
		Template: *raw,
		Replicas: 1,
		Runtime: v1alpha1.RuntimeSpec{
			Protocol: v1alpha1.ProtocolOpenAI,
			Model:    "demo",
			Path:     v1alpha1.InferencePathChatCompletions,
			Port:     8000,
		},
	}
}

// TestEffectiveTemplateIsIdempotent 验证重复计算得到同一份模板与同一组标识。
func TestEffectiveTemplateIsIdempotent(t *testing.T) {
	spec := testSpec()

	firstTemplate, firstIdentity, err := EffectiveTemplate(spec)
	if err != nil {
		t.Fatalf("首次计算失败: %v", err)
	}
	secondTemplate, secondIdentity, err := EffectiveTemplate(spec)
	if err != nil {
		t.Fatalf("再次计算失败: %v", err)
	}

	if firstIdentity != secondIdentity {
		t.Fatalf("标识不稳定：%+v != %+v", firstIdentity, secondIdentity)
	}
	if firstTemplate.Labels[v1alpha1.LabelRelease] != secondTemplate.Labels[v1alpha1.LabelRelease] {
		t.Fatal("release 标签不稳定")
	}
}

// TestStripManagedMetadataRemovesDerivedFields 验证派生字段被移除。
func TestStripManagedMetadataRemovesDerivedFields(t *testing.T) {
	spec := testSpec()
	effective, _, err := EffectiveTemplate(spec)
	if err != nil {
		t.Fatalf("计算有效模板失败: %v", err)
	}

	// 模拟 workload 注入过的模板：受管标签与哈希注解都在。
	if effective.Labels == nil {
		effective.Labels = map[string]string{}
	}
	if effective.Annotations == nil {
		effective.Annotations = map[string]string{}
	}
	effective.Labels[v1alpha1.LabelName] = "demo"
	effective.Labels[v1alpha1.LabelRelease] = "release-a"
	effective.Annotations[v1alpha1.AnnotationTemplateHash] = "hash-a"

	clean := stripManagedMetadata(effective)
	if _, ok := clean.Labels[v1alpha1.LabelName]; ok {
		t.Fatal("LabelName 应被移除")
	}
	if _, ok := clean.Labels[v1alpha1.LabelRelease]; ok {
		t.Fatal("LabelRelease 应被移除")
	}
	if _, ok := clean.Annotations[v1alpha1.AnnotationTemplateHash]; ok {
		t.Fatal("template-hash 注解应被移除")
	}
	if _, ok := clean.Annotations[v1alpha1.AnnotationRuntimeConfig]; ok {
		t.Fatal("runtime 配置注解应被移除")
	}

	// 移除两次与移除一次结果相同：规范化必须幂等。
	again := stripManagedMetadata(clean)
	firstHash, err := templateHashOf(clean)
	if err != nil {
		t.Fatalf("重算模板哈希失败: %v", err)
	}
	secondHash, err := templateHashOf(again)
	if err != nil {
		t.Fatalf("重算模板哈希失败: %v", err)
	}
	if firstHash != secondHash {
		t.Fatal("重复移除受管元数据后模板哈希应保持不变")
	}
}

// TestTemplateChangeChangesRelease 验证模板变化产生新的 release。
func TestTemplateChangeChangesRelease(t *testing.T) {
	spec := testSpec()
	_, before, err := EffectiveTemplate(spec)
	if err != nil {
		t.Fatalf("计算失败: %v", err)
	}

	changed := testSpec()
	template, err := changed.PodTemplate()
	if err != nil {
		t.Fatalf("解析模板失败: %v", err)
	}
	template.Spec.Containers[0].Image = "example/engine:2"
	raw, err := v1alpha1.RawPodTemplateSpec(template)
	if err != nil {
		t.Fatalf("序列化模板失败: %v", err)
	}
	changed.Template = *raw

	_, after, err := EffectiveTemplate(changed)
	if err != nil {
		t.Fatalf("计算失败: %v", err)
	}
	if before.Release == after.Release {
		t.Fatal("镜像变化必须产生新的 release")
	}
	if before.TemplateHash == after.TemplateHash {
		t.Fatal("镜像变化必须产生新的 template-hash")
	}
}

// TestRuntimeChangeChangesRelease 验证 runtime 变化进入模板哈希，产生新的 release。
func TestRuntimeChangeChangesRelease(t *testing.T) {
	spec := testSpec()
	_, before, err := EffectiveTemplate(spec)
	if err != nil {
		t.Fatalf("计算失败: %v", err)
	}

	changed := testSpec()
	changed.Runtime.Model = "another-model"

	_, after, err := EffectiveTemplate(changed)
	if err != nil {
		t.Fatalf("计算失败: %v", err)
	}
	if before.Release == after.Release {
		t.Fatal("runtime.model 变化必须产生新的 release")
	}
	if before.Fingerprint == after.Fingerprint {
		t.Fatal("runtime.model 变化必须改变内容指纹")
	}
}

// TestReplicasChangeKeepsFingerprint 验证副本数不进内容指纹。
func TestReplicasChangeKeepsFingerprint(t *testing.T) {
	spec := testSpec()
	_, before, err := EffectiveTemplate(spec)
	if err != nil {
		t.Fatalf("计算失败: %v", err)
	}

	scaled := testSpec()
	scaled.Replicas = 3

	_, after, err := EffectiveTemplate(scaled)
	if err != nil {
		t.Fatalf("计算失败: %v", err)
	}
	if before.Release != after.Release {
		t.Fatal("副本数变化不应产生新的 release")
	}
	if before.Fingerprint != after.Fingerprint {
		t.Fatal("副本数变化不应改变内容指纹")
	}
}

// TestTemplateHashIgnoresNilAndEmpty 验证 nil 与空容器归一。
func TestTemplateHashIgnoresNilAndEmpty(t *testing.T) {
	withNil := &corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{
		Name: "engine",
		Env:  nil,
	}}}}
	withEmpty := &corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{
		Name: "engine",
		Env:  []corev1.EnvVar{},
	}}}}

	first, err := templateHashOf(withNil)
	if err != nil {
		t.Fatalf("计算失败: %v", err)
	}
	second, err := templateHashOf(withEmpty)
	if err != nil {
		t.Fatalf("计算失败: %v", err)
	}
	if first != second {
		t.Fatal("nil 与空切片应得到相同的模板哈希")
	}

	// 直接校验 canonicalJSON：即便字段没有 omitempty，nil、空切片与空 map 也应归一。
	rawNil, err := canonicalJSON(map[string]any{"name": "engine", "env": nil, "labels": map[string]any{}})
	if err != nil {
		t.Fatalf("canonicalJSON 失败: %v", err)
	}
	rawEmpty, err := canonicalJSON(map[string]any{"name": "engine", "env": []any{}})
	if err != nil {
		t.Fatalf("canonicalJSON 失败: %v", err)
	}
	if string(rawNil) != string(rawEmpty) {
		t.Fatalf("nil 与空容器应产出一致的规范 JSON：%s != %s", rawNil, rawEmpty)
	}
}

// TestGPUResourceName 验证从模板推断 GPU 资源名。
func TestGPUResourceName(t *testing.T) {
	template := &corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{
		Name: "engine",
		Resources: corev1.ResourceRequirements{
			Limits: corev1.ResourceList{
				"nvidia.com/mig-1g.5gb": resource.MustParse("1"),
			},
		},
	}}}}
	if got := gpuResourceName(template); got != "nvidia.com/mig-1g.5gb" {
		t.Fatalf("期望识别 MIG 资源名，实际 %q", got)
	}

	empty := &corev1.PodTemplateSpec{}
	if got := gpuResourceName(empty); got != v1alpha1.ResourceNvidiaGPU {
		t.Fatalf("默认资源名应为 %q，实际 %q", v1alpha1.ResourceNvidiaGPU, got)
	}
}

// TestShortDigest 验证短哈希截断。
func TestShortDigest(t *testing.T) {
	if got := ShortDigest(testRevision); len(got) != ShortHashLength {
		t.Fatalf("短哈希长度应为 %d，实际 %d", ShortHashLength, len(got))
	}
	if got := ShortDigest("abc"); got != "abc" {
		t.Fatalf("短于阈值时应原样返回，实际 %q", got)
	}
}

// TestNewOperationID 验证 operation ID 非空且不重复。
func TestNewOperationID(t *testing.T) {
	first, err := NewOperationID()
	if err != nil {
		t.Fatalf("生成失败: %v", err)
	}
	second, err := NewOperationID()
	if err != nil {
		t.Fatalf("生成失败: %v", err)
	}
	if first == "" || len(first) != 16 {
		t.Fatalf("operation ID 应是 16 位十六进制，实际 %q", first)
	}
	if first == second {
		t.Fatal("两次生成不应相同")
	}
	if strings.ContainsAny(first, "GHIJKLMNOPQRSTUVWXYZ") {
		t.Fatalf("operation ID 应是小写十六进制，实际 %q", first)
	}
}
