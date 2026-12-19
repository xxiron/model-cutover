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

// Package accept 实现真实生成验收。
//
// 只有一个判据：正确模型返回实际的非空生成内容。角色事件、空响应、HTTP 200 与
// Pod Running 都不算通过。验收直连候选 Pod，不经过 Service，也不涉及性能门栏。
package accept

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/xxiron/model-cutover/internal/auth"
	"github.com/xxiron/model-cutover/internal/clock"
	"github.com/xxiron/model-cutover/internal/protocol"
)

// 验收的行为参数。它们是实现细节，不属于 CRD 契约。
const (
	// Concurrency 是候选 Pod 之间真实生成验收的并发上限。
	Concurrency = 4
	// MaxTokens 是验收请求的生成上限：要求非空生成即可，不做性能门栏。
	MaxTokens = 16
	// defaultTimeout 是单次验收请求的默认超时。
	defaultTimeout = 30 * time.Second
)

// acceptancePrompt 是验收用的短输入。要求的是「能生成」，不是延迟或吞吐。
const acceptancePrompt = "Say hi."

// Failure 是验收失败的分类。控制器把不同分类报告成不同原因，便于区分
// 「网络不通」「凭据错误」「模型错误」，而不是笼统的「没测到」。
type Failure string

const (
	// FailureNone 表示通过。
	FailureNone Failure = ""
	// FailurePodIPMissing 表示 Pod 还没有 IP，等下一轮。
	FailurePodIPMissing Failure = "PodIPMissing"
	// FailureUnreachable 表示连接失败或超时。
	FailureUnreachable Failure = "Unreachable"
	// FailureAuthRejected 表示 401/403，凭据或 Secret 引用有问题。
	FailureAuthRejected Failure = "AuthRejected"
	// FailureModelRejected 表示 4xx（除鉴权），通常是模型 id 或路径不对。
	FailureModelRejected Failure = "ModelRejected"
	// FailureModelDiscoveryFailed 表示 /v1/models 取不到唯一模型 id。
	FailureModelDiscoveryFailed Failure = "ModelDiscoveryFailed"
	// FailureEmptyGeneration 表示 200 但没有生成内容。
	FailureEmptyGeneration Failure = "EmptyGeneration"
	// FailureBadResponse 表示响应无法解析或服务端 5xx。
	FailureBadResponse Failure = "BadResponse"
	// FailureSecretUnavailable 表示凭据读取失败。
	FailureSecretUnavailable Failure = "SecretUnavailable"
)

// Target 是一个待验收的候选实例。
//
// 只保留发起请求所需的事实。验收结论与 Pod 身份（UID、容器 ID、重启次数）的绑定
// 由 controller 的证据缓存负责，不属于协议交互的入参。
type Target struct {
	Namespace string
	PodIP     string
	Port      int32
}

// Config 是一次验收的运行配置。
type Config struct {
	Path string
	// Model 留空时从 GET /v1/models 发现，且只接受唯一结果。
	Model         string
	AuthSecretRef string
	Timeout       time.Duration
}

// Verdict 是一次验收结论。
type Verdict struct {
	Accepted bool    `json:"accepted"`
	Failure  Failure `json:"failure,omitempty"`
	Model    string  `json:"model,omitempty"`
	Detail   string  `json:"detail,omitempty"`
}

// Verifier 是真实生成验收的接口形态。控制器只依赖接口，envtest 里换成 stub。
type Verifier interface {
	Verify(ctx context.Context, target Target, config Config) Verdict
}

// HTTPVerifier 是生产实现。
type HTTPVerifier struct {
	// Tokens 解析 config.AuthSecretRef 指向的 Bearer token；nil 表示不配鉴权。
	Tokens auth.TokenSource
	// NewClient 用于测试注入受控 HTTP client；nil 时按超时新建。
	NewClient func(timeout time.Duration) *http.Client
	// Clock 是注入的时钟，nil 时用 clock.Real{}。
	Clock clock.Clock
}

// Verify 直连候选 Pod 发一次短输入生成请求。
func (v *HTTPVerifier) Verify(ctx context.Context, target Target, config Config) Verdict {
	if strings.TrimSpace(target.PodIP) == "" {
		return Verdict{Failure: FailurePodIPMissing, Detail: "Pod 还没有 IP"}
	}

	timeout := config.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	httpClient := v.httpClient(timeout)
	defer httpClient.CloseIdleConnections()

	token, err := v.resolveToken(ctx, target.Namespace, config.AuthSecretRef)
	if err != nil {
		return Verdict{Failure: FailureSecretUnavailable, Detail: err.Error()}
	}

	baseURL := "http://" + net.JoinHostPort(target.PodIP, strconv.Itoa(int(target.Port)))
	modelID, verdict := resolveModel(ctx, httpClient, baseURL, config, timeout, token)
	if verdict.Failure != FailureNone {
		return verdict
	}

	body, _, callErr := protocol.Completion(ctx, httpClient, baseURL, protocol.Request{
		Path:        config.Path,
		Model:       modelID,
		Prompt:      acceptancePrompt,
		MaxTokens:   MaxTokens,
		Temperature: 0,
		AuthToken:   token,
	}, timeout, v.now)
	if callErr != nil {
		return verdictFor(callErr, modelID)
	}
	if !protocol.HasToken(config.Path, body) {
		return Verdict{
			Failure: FailureEmptyGeneration,
			Model:   modelID,
			Detail:  "响应 200 但没有生成内容",
		}
	}
	return Verdict{Accepted: true, Model: modelID}
}

// resolveModel 取本次验收使用的模型 id。
//
// 显式配置优先；未配置时只接受唯一发现结果，多个 id 视为配置错误：
// 取第一个等于随机挑一个，请求会静默打到错的模型上。
func resolveModel(
	ctx context.Context,
	httpClient *http.Client,
	baseURL string,
	config Config,
	timeout time.Duration,
	token string,
) (string, Verdict) {
	if model := strings.TrimSpace(config.Model); model != "" {
		return model, Verdict{}
	}

	ids, err := protocol.ModelIDs(ctx, httpClient, baseURL, timeout, token)
	if err != nil {
		verdict := verdictFor(err, "")
		verdict.Failure = FailureModelDiscoveryFailed
		return "", verdict
	}
	if len(ids) > 1 {
		return "", Verdict{
			Failure: FailureModelDiscoveryFailed,
			Detail: fmt.Sprintf("服务返回了 %d 个模型 id（%s），无法确定该用哪一个；请在 runtime.model 里显式指定",
				len(ids), strings.Join(ids, "、")),
		}
	}
	return ids[0], Verdict{}
}

// verdictFor 把协议层错误映射成验收失败分类。
func verdictFor(err *protocol.Error, modelID string) Verdict {
	failure := FailureBadResponse
	switch {
	case err.Kind == protocol.ErrTransport, err.Kind == protocol.ErrTimeout:
		failure = FailureUnreachable
	case err.Kind == protocol.ErrStatus && (err.StatusCode == http.StatusUnauthorized || err.StatusCode == http.StatusForbidden):
		failure = FailureAuthRejected
	case err.Kind == protocol.ErrStatus && err.StatusCode >= 400 && err.StatusCode < 500:
		failure = FailureModelRejected
	}
	return Verdict{Failure: failure, Model: modelID, Detail: err.Error()}
}

// resolveToken 取本次验收的 Bearer token；没配 authSecretRef 或没有注入 TokenSource 时返回空串。
func (v *HTTPVerifier) resolveToken(ctx context.Context, namespace, secretName string) (string, error) {
	if strings.TrimSpace(secretName) == "" || v.Tokens == nil {
		return "", nil
	}
	return v.Tokens.Token(ctx, namespace, secretName)
}

// httpClient 返回受控 HTTP client，禁用代理与重定向。
func (v *HTTPVerifier) httpClient(timeout time.Duration) *http.Client {
	if v.NewClient != nil {
		return v.NewClient(timeout)
	}
	return protocol.NewClient(timeout, Concurrency)
}

// now 返回注入的时钟。
func (v *HTTPVerifier) now() time.Time {
	if v.Clock != nil {
		return v.Clock.Now()
	}
	return (clock.Real{}).Now()
}

var _ Verifier = (*HTTPVerifier)(nil)
