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

// maxResponseBytes 是响应体的读取上限。探测只关心有没有 token 和首字节时刻，
// 不需要把整段生成结果攒下来；加上限是为了别被异常大的响应拖住。
const maxResponseBytes = 1 << 20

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
	// Temperature 固定 0：探测要的是稳定延迟，不是采样多样性。
	Temperature float64
	// AuthToken 是 OpenAI 兼容服务的 Bearer token，来自 Secret 引用。
	//
	// 刻意不放进 json tag、也不实现 String()：它会出现在日志和 status 的
	// fmt 输出里，一旦被序列化就是凭据泄漏（方案 3.2「不把凭据写入 status 或日志」）。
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
// stream=false 是有意的：vLLM 在生成完成前不回收响应头，所以「首字节到达」
// 就是首 token 到达的近似时刻；max_tokens=1 时这个近似只差一个 token 的解码时间。
// 改成 streaming 之后首字节是 SSE 的首个事件帧，要另算，不在本期。
func BuildBody(r Request) ([]byte, error) {
	if r.Path == v1alpha1.InferencePathCompletions {
		return json.Marshal(completionRequest{
			Model:       r.Model,
			Prompt:      r.Prompt,
			MaxTokens:   r.MaxTokens,
			Temperature: r.Temperature,
			Stream:      false,
		})
	}
	return json.Marshal(chatCompletionRequest{
		Model:       r.Model,
		Messages:    []chatMessage{{Role: "user", Content: r.Prompt}},
		MaxTokens:   r.MaxTokens,
		Temperature: r.Temperature,
		Stream:      false,
	})
}

// response 是 OpenAI 兼容响应里探测关心的字段。
type response struct {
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

// HasToken 判「200 且有 token」。
// chat 看 message.content，completions 看 text；两者都空时再看 usage.completion_tokens，
// 免得只把 token 数记在 usage 里的实现被误判成空响应。
func HasToken(path string, body []byte) bool {
	var resp response
	if err := json.Unmarshal(body, &resp); err != nil {
		return false
	}
	if len(resp.Choices) == 0 {
		return false
	}
	choice := resp.Choices[0]
	if path == v1alpha1.InferencePathCompletions {
		if strings.TrimSpace(choice.Text) != "" {
			return true
		}
	} else if strings.TrimSpace(choice.Message.Content) != "" ||
		strings.TrimSpace(choice.Message.ReasoningContent) != "" {
		return true
	}
	return resp.Usage.CompletionTokens > 0
}

// ModelIDs 从 GET /v1/models 取模型 id 列表。
//
// 只负责「取到列表」，不在协议层决定用哪一个：多值时报错要由调用方带着
// spec.runtime.model 的上下文来说明改法，这层拿不到那个信息。
func ModelIDs(ctx context.Context, c *http.Client, base string, timeout time.Duration, token string) ([]string, *Error) {
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, base+"/v1/models", nil)
	if err != nil {
		return nil, &Error{Kind: ErrResponse, Msg: "构造 /v1/models 请求失败", Err: err}
	}
	SetAuth(req, token)

	resp, err := c.Do(req)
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

	var out struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, &Error{Kind: ErrResponse, Msg: "解析 /v1/models 响应失败", Err: err}
	}

	ids := make([]string, 0, len(out.Data))
	for _, d := range out.Data {
		if id := strings.TrimSpace(d.ID); id != "" {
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
// now 是注入的时钟：envtest 里探测用假时钟，TTFT 必须落在同一条时间轴上，
// 直接用 time.Now 会让用例和生产的判定口径分家。
func Completion(
	ctx context.Context,
	c *http.Client,
	base string,
	req Request,
	timeout time.Duration,
	now func() time.Time,
) ([]byte, time.Duration, *Error) {
	payload, err := BuildBody(req)
	if err != nil {
		return nil, 0, &Error{Kind: ErrResponse, Msg: "构造请求体失败", Err: err}
	}

	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodPost, base+req.Path, bytes.NewReader(payload))
	if err != nil {
		return nil, 0, &Error{Kind: ErrResponse, Msg: "构造请求失败", Err: err}
	}
	httpReq.Header.Set("Content-Type", "application/json")
	SetAuth(httpReq, req.AuthToken)

	if now == nil {
		now = time.Now
	}
	start := now()

	resp, err := c.Do(httpReq)
	if err != nil {
		return nil, 0, Classify(ctx, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, 0, &Error{Kind: ErrStatus, StatusCode: resp.StatusCode, Msg: fmt.Sprintf("返回 HTTP %d", resp.StatusCode)}
	}

	body, ttft, ierr := readBody(ctx, resp.Body, start, now)
	if ierr != nil {
		return nil, 0, ierr
	}
	return body, ttft, nil
}

// SetAuth 按 OpenAI 兼容服务的惯例挂 Bearer token。
//
// 空 token 表示该服务不校验鉴权，不发空的 Authorization 头：某些网关看到
// 空的 Authorization 会直接返回 401，而没这个头时反而放行。
func SetAuth(req *http.Request, token string) {
	if strings.TrimSpace(token) == "" {
		return
	}
	req.Header.Set("Authorization", "Bearer "+token)
}

// readBody 读响应体，并在读到第一个字节时记下首字节延迟。
func readBody(ctx context.Context, body io.Reader, start time.Time, now func() time.Time) ([]byte, time.Duration, *Error) {
	limited := io.LimitReader(body, maxResponseBytes)
	buf := make([]byte, 0, 4096)
	chunk := make([]byte, 4096)
	first := true
	var ttft time.Duration
	for {
		n, err := limited.Read(chunk)
		if n > 0 {
			if first {
				ttft = now().Sub(start)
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
	return buf, ttft, nil
}
