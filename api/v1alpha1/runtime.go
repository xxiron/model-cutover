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

import "strings"

// RuntimeSpec 是推理引擎的协议层配置。
//
// 这里没有 engine 字段：引擎名不能代表实际协议行为，兼容性按接口行为判断。
type RuntimeSpec struct {
	// Protocol 是服务协议，本期只支持 openai。
	// +kubebuilder:validation:Enum=openai
	// +kubebuilder:default="openai"
	// +optional
	Protocol string `json:"protocol,omitempty"`

	// Model 是请求体的 model 字段。留空时从 GET /v1/models 唯一发现，
	// 发现多个即视为配置错误。
	// +optional
	Model string `json:"model,omitempty"`

	// Path 是真实生成验收使用的推理路径。
	// +kubebuilder:validation:Enum=/v1/chat/completions;/v1/completions
	// +kubebuilder:default="/v1/chat/completions"
	// +optional
	Path string `json:"path,omitempty"`

	// Port 是容器内推理服务的监听端口，必须与模板里名为 http 的容器端口一致。
	// +kubebuilder:default=8000
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +optional
	Port int32 `json:"port,omitempty"`

	// AuthSecretRef 是同一 namespace 下版本化 immutable Secret 的名字。
	// 只保存引用与对象身份，不保存 token 明文或摘要。
	// +optional
	AuthSecretRef string `json:"authSecretRef,omitempty"`
}

// ProtocolOrDefault 把空值折成默认协议。
func (s RuntimeSpec) ProtocolOrDefault() string {
	if strings.TrimSpace(s.Protocol) == "" {
		return ProtocolOpenAI
	}
	return s.Protocol
}

// PathOrDefault 返回验收使用的推理路径。
func (s RuntimeSpec) PathOrDefault() string {
	if s.Path == InferencePathCompletions {
		return InferencePathCompletions
	}
	return InferencePathChatCompletions
}

// PortOrDefault 返回容器内推理端口。
func (s RuntimeSpec) PortOrDefault() int32 {
	if s.Port > 0 {
		return s.Port
	}
	return DefaultRuntimePort
}

// RuntimeSnapshot 保存发布时生效的运行配置。
//
// 恢复时必须用快照里的这份，不用当时的 spec：用户在被拒绝的发布期间改了 spec，
// 恢复不该跟着用新值。
type RuntimeSnapshot struct {
	// Protocol 是发布时使用的协议。
	// +optional
	Protocol string `json:"protocol,omitempty"`

	// Model 是发布时使用的模型 id。留空表示由验收时发现。
	// +optional
	Model string `json:"model,omitempty"`

	// Path 是发布时使用的推理路径。
	// +optional
	Path string `json:"path,omitempty"`

	// Port 是发布时使用的容器内推理端口。
	// +optional
	Port int32 `json:"port,omitempty"`

	// AuthSecretRef 是发布时使用的凭据引用。
	// +optional
	AuthSecretRef string `json:"authSecretRef,omitempty"`
}

// Snapshot 从 runtime 配置生成快照。
func (s RuntimeSpec) Snapshot() RuntimeSnapshot {
	return RuntimeSnapshot{
		Protocol:      s.ProtocolOrDefault(),
		Model:         strings.TrimSpace(s.Model),
		Path:          s.PathOrDefault(),
		Port:          s.PortOrDefault(),
		AuthSecretRef: strings.TrimSpace(s.AuthSecretRef),
	}
}

// AsSpec 把快照还原成 RuntimeSpec，供恢复时按旧配置重新验收。
func (s RuntimeSnapshot) AsSpec() RuntimeSpec {
	return RuntimeSpec(s)
}
