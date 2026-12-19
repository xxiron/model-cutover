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

package protocol

// 本文件是 OpenAI 兼容协议的实现：请求体构造、响应校验、模型发现、单次推理调用。
//
// 真实生成验收（internal/accept）走这里。协议细节只在这一处维护，
// 避免请求体与响应解析出现两份口径。

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/xxiron/model-cutover/api/v1alpha1"
)

// maxResponseBytes 是响应体的读取上限。验收只关心有没有生成内容和首字节时刻，
// 不需要把整段生成结果攒下来；加上限是为了别被异常大的响应拖住。
const maxResponseBytes = 1 << 20

// modelsPath 是 OpenAI 兼容协议的模型发现路径。
const modelsPath = "/v1/models"

// Request 是一次 OpenAI 兼容推理请求。
//
// 只描述协议要求的字段，不带 CR 概念：MaxTokens 用多少由调用方按场景决定。
type Request struct {
	// Path 是 /v1/chat/completions 或 /v1/completions。
	Path string
	// Model 是请求体的 model 字段。
	Model string
	// Prompt 是用户输入。
	Prompt string
	// MaxTokens 是生成上限。
	MaxTokens int
	// Temperature 固定 0：验收要的是确定性生成，不是采样多样性。
	Temperature float64
	// AuthToken 是 OpenAI 兼容服务的 Bearer token，来自 Secret 引用。
	//
	// 刻意不放进 json tag、也不实现 String()：避免序列化或格式化输出时
	// 将凭据写入 status 或日志。
	AuthToken string `json:"-"`
}

// chatMessage 是 chat 路径的一条 message。
type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// chatCompletionRequest 是 Path 为 /v1/chat/completions 时的请求体。
type chatCompletionRequest struct {
	Model       string        `json:"model"`
	Messages    []chatMessage `json:"messages"`
	MaxTokens   int           `json:"max_tokens"`
	Temperature float64       `json:"temperature"`
	Stream      bool          `json:"stream"`
}

// completionRequest 是 Path 为 /v1/completions 时的请求体。
type completionRequest struct {
	Model       string  `json:"model"`
	Prompt      string  `json:"prompt"`
	MaxTokens   int     `json:"max_tokens"`
	Temperature float64 `json:"temperature"`
	Stream      bool    `json:"stream"`
}

// BuildBody 按 OpenAI 兼容协议构造请求体：
// chat 路径用 messages，completions 路径用 prompt；一律 stream=false。
//
// 使用非流式请求便于直接解析完整 JSON 响应并校验实际生成内容，避免额外维护 SSE 帧解析。
func BuildBody(request Request) ([]byte, error) {
	if request.Path == v1alpha1.InferencePathCompletions {
		return json.Marshal(completionRequest{
			Model:       request.Model,
			Prompt:      request.Prompt,
			MaxTokens:   request.MaxTokens,
			Temperature: request.Temperature,
			Stream:      false,
		})
	}
	return json.Marshal(chatCompletionRequest{
		Model:       request.Model,
		Messages:    []chatMessage{{Role: "user", Content: request.Prompt}},
		MaxTokens:   request.MaxTokens,
		Temperature: request.Temperature,
		Stream:      false,
	})
}

// completionResponse 是 OpenAI 兼容推理响应里验收关心的字段。
type completionResponse struct {
	Choices []struct {
		Text    string `json:"text"`
		Message struct {
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
		} `json:"message"`
	} `json:"choices"`
	Usage struct {
		CompletionTokens int64 `json:"completion_tokens"`
	} `json:"usage"`
}

// modelsResponse 是 GET /v1/models 响应里的模型列表结构。
type modelsResponse struct {
	Data []struct {
		ID string `json:"id"`
	} `json:"data"`
}

// HasToken 判「200 且有 token」。
// chat 看 message.content，completions 看 text；两者都空时再看 usage.completion_tokens，
// 免得只把 token 数记在 usage 里的实现被误判成空响应。
func HasToken(path string, body []byte) bool {
	var parsed completionResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return false
	}
	if len(parsed.Choices) == 0 {
		return false
	}
	choice := parsed.Choices[0]
	if path == v1alpha1.InferencePathCompletions {
		if strings.TrimSpace(choice.Text) != "" {
			return true
		}
	} else if strings.TrimSpace(choice.Message.Content) != "" ||
		strings.TrimSpace(choice.Message.ReasoningContent) != "" {
		return true
	}
	return parsed.Usage.CompletionTokens > 0
}

// ModelIDs 从 GET /v1/models 取模型 id 列表。
//
// 只负责「取到列表」，不在协议层决定用哪一个：多值时报错要由调用方带着
// spec.runtime.model 的上下文来说明改法，这层拿不到那个信息。
func ModelIDs(
	ctx context.Context,
	httpClient *http.Client,
	baseURL string,
	timeout time.Duration,
	token string,
) ([]string, *Error) {
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodGet, baseURL+modelsPath, nil)
	if err != nil {
		return nil, &Error{Kind: ErrResponse, Msg: "构造 /v1/models 请求失败", Err: err}
	}
	SetAuth(httpReq, token)

	resp, err := httpClient.Do(httpReq)
	if err != nil {
		return nil, Classify(ctx, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, &Error{Kind: ErrStatus, StatusCode: resp.StatusCode, Msg: fmt.Sprintf("/v1/models 返回 HTTP %d", resp.StatusCode)}
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return nil, Classify(ctx, err)
	}

	var listResponse modelsResponse
	if err := json.Unmarshal(body, &listResponse); err != nil {
		return nil, &Error{Kind: ErrResponse, Msg: "解析 /v1/models 响应失败", Err: err}
	}

	ids := make([]string, 0, len(listResponse.Data))
	for _, item := range listResponse.Data {
		if id := strings.TrimSpace(item.ID); id != "" {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil, &Error{Kind: ErrResponse, Msg: "取不到 /v1/models 的模型 id"}
	}
	return ids, nil
}

// Completion 发一次推理请求，返回响应体与首字节延迟。
//
// now 是注入的时钟：测试里用假时钟时，首字节延迟必须落在同一条时间轴上，
// 直接用 time.Now 会让用例和生产的计时口径分家。
func Completion(
	ctx context.Context,
	httpClient *http.Client,
	baseURL string,
	request Request,
	timeout time.Duration,
	now func() time.Time,
) ([]byte, time.Duration, *Error) {
	payload, err := BuildBody(request)
	if err != nil {
		return nil, 0, &Error{Kind: ErrResponse, Msg: "构造请求体失败", Err: err}
	}

	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodPost, baseURL+request.Path, bytes.NewReader(payload))
	if err != nil {
		return nil, 0, &Error{Kind: ErrResponse, Msg: "构造请求失败", Err: err}
	}
	httpReq.Header.Set("Content-Type", "application/json")
	SetAuth(httpReq, request.AuthToken)

	if now == nil {
		now = time.Now
	}
	start := now()

	resp, err := httpClient.Do(httpReq)
	if err != nil {
		return nil, 0, Classify(ctx, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, 0, &Error{Kind: ErrStatus, StatusCode: resp.StatusCode, Msg: fmt.Sprintf("返回 HTTP %d", resp.StatusCode)}
	}

	body, firstByteLatency, readErr := readBody(ctx, resp.Body, start, now)
	if readErr != nil {
		return nil, 0, readErr
	}
	return body, firstByteLatency, nil
}

// SetAuth 按 OpenAI 兼容服务的惯例挂 Bearer token。
//
// 空 token 表示该服务不校验鉴权，不发空的 Authorization 头：某些网关看到
// 空的 Authorization 会直接返回 401，而没这个头时反而放行。
func SetAuth(request *http.Request, token string) {
	if strings.TrimSpace(token) == "" {
		return
	}
	request.Header.Set("Authorization", "Bearer "+token)
}

// readBody 读响应体，并在读到第一个字节时记下首字节延迟。
func readBody(ctx context.Context, body io.Reader, start time.Time, now func() time.Time) ([]byte, time.Duration, *Error) {
	limited := io.LimitReader(body, maxResponseBytes)
	buf := make([]byte, 0, 4096)
	chunk := make([]byte, 4096)
	first := true
	var firstByteLatency time.Duration
	for {
		n, err := limited.Read(chunk)
		if n > 0 {
			if first {
				firstByteLatency = now().Sub(start)
				first = false
			}
			buf = append(buf, chunk[:n]...)
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, 0, Classify(ctx, err)
		}
	}
	return buf, firstByteLatency, nil
}
