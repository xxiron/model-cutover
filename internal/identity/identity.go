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

// Package identity 负责四类标识的计算：
//
//	revision 短哈希  权重 digest 内容哈希的前 12 位，只写标签，仅用于展示；
//	template-hash    有效运行模板规范化 JSON 的完整 SHA-256；
//	release          部署单元短哈希 = sha256(digest + template-hash) 的前 12 位；
//	fingerprint      内容指纹，用于判断「是不是同一份内容」。
//
// 职责边界：
//   - 本包只负责「规范化模板 + 算标识」，不写对象标签，也不生成 Deployment；
//     受管标签由 workload.Build 注入，这样标识与对象装配各只有一处。
//   - 影响运行内容的 runtime 与 GPU 配置进模板注解，因此改它们会产生新的 release。
package identity

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"

	"github.com/xxiron/model-cutover/api/v1alpha1"
)

// ShortHashLength 是 revision 与 release 短哈希的长度。
const ShortHashLength = 12

// ReleaseIdentity 是一份发布内容的全部标识。
type ReleaseIdentity struct {
	// RevisionDigest 是完整权重 digest，写进注解并参与 release 计算。
	RevisionDigest string
	// TemplateHash 是规范化模板的完整 SHA-256。
	TemplateHash string
	// Release 是部署单元短哈希，用作 selector 与 Deployment 名后缀。
	Release string
	// GPUResource 是本次发布使用的 GPU 扩展资源名，只用于身份比较与展示。
	GPUResource string
	// Fingerprint 是内容指纹，只用于比较。
	Fingerprint string
}

// EffectiveTemplate 返回「有效运行模板」和对应的标识。
//
// 顺序不能变，否则 release 与 template-hash 会互相依赖：
//  1. 移除派生标签与哈希字段，保证规范化幂等；
//  2. 注入决定运行内容、且不依赖 release 的元数据（digest、runtime、GPU 配置）；
//  3. 计算 template-hash；
//  4. 由 digest 与 template-hash 计算 release；
//  5. 计算内容指纹。
//
// 重复调用同一输入会得到同一份模板与同一组标识。
func EffectiveTemplate(spec *v1alpha1.ModelCutoverSpec) (*corev1.PodTemplateSpec, ReleaseIdentity, error) {
	userTemplate, err := spec.PodTemplate()
	if err != nil {
		return nil, ReleaseIdentity{}, fmt.Errorf("identity: 解析 spec.template 失败: %w", err)
	}
	if userTemplate == nil {
		return nil, ReleaseIdentity{}, fmt.Errorf("identity: spec.template 为空")
	}

	normalized := stripManagedMetadata(userTemplate)
	revisionDigest := strings.TrimSpace(spec.Revision)
	if err := injectRunMetadata(normalized, revisionDigest, spec); err != nil {
		return nil, ReleaseIdentity{}, err
	}

	templateHash, err := templateHashOf(normalized)
	if err != nil {
		return nil, ReleaseIdentity{}, err
	}

	releaseIdentity := ReleaseIdentity{
		RevisionDigest: revisionDigest,
		TemplateHash:   templateHash,
		Release:        releaseOf(revisionDigest, templateHash),
		GPUResource:    gpuResourceName(normalized),
	}
	releaseIdentity.Fingerprint = fingerprintOf(releaseIdentity, spec)
	return normalized, releaseIdentity, nil
}

// stripManagedMetadata 移除控制器接管的标签与注解，返回副本。
func stripManagedMetadata(template *corev1.PodTemplateSpec) *corev1.PodTemplateSpec {
	clean := template.DeepCopy()
	for _, key := range []string{
		v1alpha1.LabelName,
		v1alpha1.LabelRevision,
		v1alpha1.LabelRelease,
	} {
		delete(clean.Labels, key)
	}
	for _, key := range []string{
		v1alpha1.AnnotationRevisionDigest,
		v1alpha1.AnnotationTemplateHash,
		v1alpha1.AnnotationOperationID,
		v1alpha1.AnnotationRuntimeConfig,
		v1alpha1.AnnotationGPUConfig,
	} {
		delete(clean.Annotations, key)
	}
	return clean
}

// injectRunMetadata 把 digest、runtime 与 GPU 配置写进模板注解。
//
// 它们决定「跑的是什么、怎么跑」，必须进 template-hash：改 runtime.model 或 GPU 后端
// 会产生新的 release，而不是复用旧 Deployment 原地改模板。
func injectRunMetadata(
	template *corev1.PodTemplateSpec,
	revisionDigest string,
	spec *v1alpha1.ModelCutoverSpec,
) error {
	runtimeSnapshot, err := json.Marshal(spec.Runtime.Snapshot())
	if err != nil {
		return fmt.Errorf("identity: 序列化 runtime 失败: %w", err)
	}
	gpuConfig, err := json.Marshal(struct {
		Mode     v1alpha1.GPUMode `json:"mode"`
		Backend  string           `json:"backend"`
		Resource string           `json:"resource"`
	}{
		Mode:     spec.GPU.ModeOrDefault(),
		Backend:  strings.TrimSpace(spec.GPU.Backend),
		Resource: gpuResourceName(template),
	})
	if err != nil {
		return fmt.Errorf("identity: 序列化 GPU 配置失败: %w", err)
	}

	annotations := ensureAnnotations(template)
	annotations[v1alpha1.AnnotationRevisionDigest] = revisionDigest
	annotations[v1alpha1.AnnotationRuntimeConfig] = string(runtimeSnapshot)
	annotations[v1alpha1.AnnotationGPUConfig] = string(gpuConfig)
	return nil
}

// templateHashOf 计算模板规范化 JSON 的 SHA-256。
func templateHashOf(template *corev1.PodTemplateSpec) (string, error) {
	if template == nil {
		return "", fmt.Errorf("identity: 模板为空")
	}
	encoded, err := json.Marshal(template)
	if err != nil {
		return "", fmt.Errorf("identity: 序列化模板失败: %w", err)
	}

	var decoded any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		return "", fmt.Errorf("identity: 反序列化模板失败: %w", err)
	}
	canonical, err := canonicalJSON(decoded)
	if err != nil {
		return "", fmt.Errorf("identity: 规范化模板失败: %w", err)
	}

	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:]), nil
}

// releaseOf 由完整 digest 与 template-hash 计算部署单元短哈希。
func releaseOf(revisionDigest, templateHash string) string {
	sum := sha256.Sum256([]byte(revisionDigest + "\n" + templateHash))
	return hex.EncodeToString(sum[:])[:ShortHashLength]
}

// ShortDigest 返回 digest 的内容短哈希，仅用于展示。
//
// 去掉 "sha256:" 这类算法前缀后再截取：标签值不允许冒号，带前缀会让 Deployment
// 直接创建失败。前缀之后的部分才是内容哈希本身。
func ShortDigest(digest string) string {
	trimmed := strings.TrimSpace(digest)
	if _, value, ok := strings.Cut(trimmed, ":"); ok && len(value) >= ShortHashLength {
		trimmed = value
	}
	if len(trimmed) <= ShortHashLength {
		return trimmed
	}
	return trimmed[:ShortHashLength]
}

// fingerprintOf 计算内容指纹。
//
// 覆盖「改变部署内容」的字段：revision、template-hash、runtime 快照、GPU 模式与资源名。
// 不覆盖副本数、更新方式、时间预算与重试标识：只改这些不算内容变化。
func fingerprintOf(releaseIdentity ReleaseIdentity, spec *v1alpha1.ModelCutoverSpec) string {
	payload := struct {
		Revision     string                   `json:"revision"`
		TemplateHash string                   `json:"templateHash"`
		Runtime      v1alpha1.RuntimeSnapshot `json:"runtime"`
		GPUMode      v1alpha1.GPUMode         `json:"gpuMode"`
		GPUResource  string                   `json:"gpuResource"`
	}{
		Revision:     releaseIdentity.RevisionDigest,
		TemplateHash: releaseIdentity.TemplateHash,
		Runtime:      spec.Runtime.Snapshot(),
		GPUMode:      spec.GPU.ModeOrDefault(),
		GPUResource:  releaseIdentity.GPUResource,
	}

	encoded, err := json.Marshal(payload)
	if err != nil {
		// payload 只含可序列化的基础类型，实际不会失败；返回固定占位值，
		// 让调用方按「内容不同」处理而不是崩溃。
		return "fingerprint-unavailable"
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

// gpuResourceName 从模板里推断本次发布使用的 GPU 扩展资源名。
//
// 它只是身份的一部分，实际资源申请量以模板为唯一来源。
func gpuResourceName(template *corev1.PodTemplateSpec) string {
	if template == nil {
		return v1alpha1.ResourceNvidiaGPU
	}
	seen := map[string]struct{}{}
	for i := range template.Spec.Containers {
		container := &template.Spec.Containers[i]
		for name := range container.Resources.Limits {
			seen[string(name)] = struct{}{}
		}
		for name := range container.Resources.Requests {
			seen[string(name)] = struct{}{}
		}
	}

	candidates := make([]string, 0, len(seen))
	for name := range seen {
		lowered := strings.ToLower(name)
		if strings.Contains(lowered, "gpu") || strings.Contains(lowered, "mig") {
			candidates = append(candidates, name)
		}
	}
	if len(candidates) == 0 {
		return v1alpha1.ResourceNvidiaGPU
	}
	slices.Sort(candidates)
	return candidates[0]
}

// NewOperationID 生成一次操作的短标识。
func NewOperationID() (string, error) {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("identity: 生成 operation ID 失败: %w", err)
	}
	return hex.EncodeToString(buf[:]), nil
}

// ensureAnnotations 保证模板带可写的注解 map。
func ensureAnnotations(template *corev1.PodTemplateSpec) map[string]string {
	if template.Annotations == nil {
		template.Annotations = map[string]string{}
	}
	return template.Annotations
}
