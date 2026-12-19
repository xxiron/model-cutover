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

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xxiron/model-cutover/api/v1alpha1"
)

// TestBuildBodyUsesPathSpecificField 验证两条推理路径分别使用 messages 与 prompt 字段。
func TestBuildBodyUsesPathSpecificField(t *testing.T) {
	chatPayload, err := BuildBody(Request{
		Path:      v1alpha1.InferencePathChatCompletions,
		Model:     "qwen2.5-0.5b",
		Prompt:    "hi",
		MaxTokens: 1,
	})
	if err != nil {
		t.Fatalf("构造 chat 请求体失败: %v", err)
	}
	var chatBody map[string]any
	if err := json.Unmarshal(chatPayload, &chatBody); err != nil {
		t.Fatalf("chat 请求体不是 JSON: %v", err)
	}
	if _, ok := chatBody["messages"]; !ok {
		t.Fatalf("chat 请求体缺 messages: %s", chatPayload)
	}
	if _, ok := chatBody["prompt"]; ok {
		t.Fatalf("chat 请求体不该有 prompt: %s", chatPayload)
	}
	if chatBody["stream"] != false {
		t.Fatalf("stream 必须是 false: %s", chatPayload)
	}
	if chatBody["max_tokens"] != float64(1) {
		t.Fatalf("max_tokens = %v，应为 1", chatBody["max_tokens"])
	}

	completionPayload, err := BuildBody(Request{
		Path:      v1alpha1.InferencePathCompletions,
		Model:     "qwen2.5-0.5b",
		Prompt:    "hi",
		MaxTokens: 1,
	})
	if err != nil {
		t.Fatalf("构造 completions 请求体失败: %v", err)
	}
	var completionBody map[string]any
	if err := json.Unmarshal(completionPayload, &completionBody); err != nil {
		t.Fatalf("completions 请求体不是 JSON: %v", err)
	}
	if _, ok := completionBody["prompt"]; !ok {
		t.Fatalf("completions 请求体缺 prompt: %s", completionPayload)
	}
	if _, ok := completionBody["messages"]; ok {
		t.Fatalf("completions 请求体不该有 messages: %s", completionPayload)
	}
}

// TestHasTokenAcceptsEveryTokenShape 验证四种有效生成形态都能被识别。
func TestHasTokenAcceptsEveryTokenShape(t *testing.T) {
	testCases := []struct {
		name string
		path string
		body string
		want bool
	}{
		{
			name: "chat 的 message.content",
			path: v1alpha1.InferencePathChatCompletions,
			body: `{"choices":[{"message":{"content":"ok"}}]}`,
			want: true,
		},
		{
			name: "推理模型的 reasoning_content 也算",
			path: v1alpha1.InferencePathChatCompletions,
			body: `{"choices":[{"message":{"reasoning_content":"thinking"}}]}`,
			want: true,
		},
		{
			name: "completions 的 text",
			path: v1alpha1.InferencePathCompletions,
			body: `{"choices":[{"text":"ok"}]}`,
			want: true,
		},
		{
			name: "内容为空但 usage 记了 token",
			path: v1alpha1.InferencePathChatCompletions,
			body: `{"choices":[{"message":{"content":""}}],"usage":{"completion_tokens":1}}`,
			want: true,
		},
		{
			name: "choices 为空",
			path: v1alpha1.InferencePathChatCompletions,
			body: `{"choices":[]}`,
			want: false,
		},
		{
			name: "内容为空白串",
			path: v1alpha1.InferencePathCompletions,
			body: `{"choices":[{"text":"   "}]}`,
			want: false,
		},
		{
			name: "不是 JSON",
			path: v1alpha1.InferencePathChatCompletions,
			body: `<html>502</html>`,
			want: false,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			if got := HasToken(testCase.path, []byte(testCase.body)); got != testCase.want {
				t.Fatalf("HasToken = %v，应为 %v（body=%s）", got, testCase.want, testCase.body)
			}
		})
	}
}

// TestModelIDs 验证模型列表解析：空列表与非 200 报错，多值原样返回给上层判定。
func TestModelIDs(t *testing.T) {
	testCases := []struct {
		name    string
		status  int
		body    string
		want    []string
		wantErr bool
	}{
		{name: "单个", status: 200, body: `{"data":[{"id":"m1"}]}`, want: []string{"m1"}},
		{name: "多个", status: 200, body: `{"data":[{"id":"m1"},{"id":"m2"}]}`, want: []string{"m1", "m2"}},
		{name: "空列表", status: 200, body: `{"data":[]}`, wantErr: true},
		{name: "空 id", status: 200, body: `{"data":[{"id":"  "}]}`, wantErr: true},
		{name: "非 200", status: 500, body: `oops`, wantErr: true},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
				writer.WriteHeader(testCase.status)
				_, _ = writer.Write([]byte(testCase.body))
			}))
			defer server.Close()

			ids, callErr := ModelIDs(context.Background(), server.Client(), server.URL, 2*time.Second, "")
			if testCase.wantErr {
				if callErr == nil {
					t.Fatalf("应当失败，实际拿到 %v", ids)
				}
				return
			}
			if callErr != nil {
				t.Fatalf("不该失败: %v", callErr)
			}
			if len(ids) != len(testCase.want) {
				t.Fatalf("拿到 %v，应为 %v", ids, testCase.want)
			}
			for i := range ids {
				if ids[i] != testCase.want[i] {
					t.Fatalf("拿到 %v，应为 %v", ids, testCase.want)
				}
			}
		})
	}
}

// TestCompletionUsesInjectedClockForTTFT 验证首字节延迟使用注入时钟计算。
func TestCompletionUsesInjectedClockForTTFT(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		_, _ = writer.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
	}))
	defer server.Close()

	current := time.Date(2026, 11, 7, 12, 0, 0, 0, time.UTC)
	now := func() time.Time {
		current = current.Add(time.Millisecond)
		return current
	}

	body, firstByteLatency, callErr := Completion(context.Background(), server.Client(), server.URL, Request{
		Path:      v1alpha1.InferencePathChatCompletions,
		Model:     "m1",
		Prompt:    "hi",
		MaxTokens: 1,
	}, 2*time.Second, now)
	if callErr != nil {
		t.Fatalf("请求失败: %v", callErr)
	}
	if !HasToken(v1alpha1.InferencePathChatCompletions, body) {
		t.Fatal("响应里应有 token")
	}
	if firstByteLatency != time.Millisecond {
		t.Fatalf("首字节延迟 = %v，应为 1ms（时钟是注入的）", firstByteLatency)
	}
}

// TestCompletionClassifiesFailures 验证非 200、连接失败与上下文取消分别归入对应错误分类。
func TestCompletionClassifiesFailures(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	_, _, callErr := Completion(context.Background(), server.Client(), server.URL, Request{
		Path:      v1alpha1.InferencePathChatCompletions,
		Model:     "m1",
		Prompt:    "hi",
		MaxTokens: 1,
	}, 2*time.Second, nil)
	if callErr == nil || callErr.Kind != ErrStatus {
		t.Fatalf("5xx 应归为 ErrStatus，实际 %+v", callErr)
	}

	// 关掉的端口：连接被拒，归传输层。
	closedServer := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	closedURL := closedServer.URL
	closedServer.Close()

	_, _, callErr = Completion(context.Background(), http.DefaultClient, closedURL, Request{
		Path: v1alpha1.InferencePathChatCompletions, Model: "m1", Prompt: "hi", MaxTokens: 1,
	}, time.Second, nil)
	if callErr == nil || callErr.Kind != ErrTransport {
		t.Fatalf("连不上应归为 ErrTransport，实际 %+v", callErr)
	}

	// 已取消的父上下文：什么都不算。
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, callErr = Completion(canceledCtx, server.Client(), server.URL, Request{
		Path: v1alpha1.InferencePathChatCompletions, Model: "m1", Prompt: "hi", MaxTokens: 1,
	}, 2*time.Second, nil)
	if callErr == nil || callErr.Kind != ErrCanceled {
		t.Fatalf("取消应归为 ErrCanceled，实际 %+v", callErr)
	}
}

// TestOnlyProtocolPackageKnowsOpenAILiterals 验证只有本包可以出现 OpenAI 协议字面量。
//
// 这条断言是「适配层没被绕过」的机械化检查：accept / controller 里再出现
// /v1/chat/completions 或 choices 解析，就说明有人又写了一份协议实现，
// 下次改协议会有两处不一致。
func TestOnlyProtocolPackageKnowsOpenAILiterals(t *testing.T) {
	root := filepath.Join("..", "..", "internal")
	// 只查带引号的字面量：注释里提到路径不算越界，真正会犯的错是新写一份
	// URL 拼接或 JSON 字段解析。
	forbiddenLiterals := []string{
		`"/v1/chat/completions"`,
		`"/v1/completions"`,
		`"/v1/models"`,
		`"choices"`,
		`"max_tokens"`,
	}
	siblingPackages := []string{"accept", "controller", "traffic", "workload", "webhook", "identity"}

	for _, pkg := range siblingPackages {
		dir := filepath.Join(root, pkg)
		err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, walkErr error) error {
			if walkErr != nil || entry.IsDir() || !strings.HasSuffix(path, ".go") {
				return walkErr
			}
			if strings.HasSuffix(path, "_test.go") {
				return nil
			}
			body, readErr := os.ReadFile(path)
			if readErr != nil {
				return readErr
			}
			text := string(body)
			for _, literal := range forbiddenLiterals {
				if strings.Contains(text, literal) {
					t.Errorf("%s 里出现了协议字面量 %q，应改为调用 internal/protocol", path, literal)
				}
			}
			return nil
		})
		if err != nil && !os.IsNotExist(err) {
			t.Fatalf("扫描 %s 失败: %v", dir, err)
		}
	}
}

// TestAuthTokenGoesOnlyInHeader 验证凭据只进入 Authorization 头，不泄漏到请求体或序列化结果中。
func TestAuthTokenGoesOnlyInHeader(t *testing.T) {
	const token = "s3cret-token"

	var gotAuth, gotBody string
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, httpReq *http.Request) {
		gotAuth = httpReq.Header.Get("Authorization")
		buf := make([]byte, 512)
		n, _ := httpReq.Body.Read(buf)
		gotBody = string(buf[:n])
		_, _ = writer.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
	}))
	defer server.Close()

	request := Request{
		Path:      v1alpha1.InferencePathChatCompletions,
		Model:     "m1",
		Prompt:    "hi",
		MaxTokens: 1,
		AuthToken: token,
	}
	if _, _, callErr := Completion(context.Background(), server.Client(), server.URL, request, 2*time.Second, nil); callErr != nil {
		t.Fatalf("请求失败: %v", callErr)
	}

	if gotAuth != "Bearer "+token {
		t.Fatalf("Authorization = %q，应为 Bearer %s", gotAuth, token)
	}
	if strings.Contains(gotBody, token) {
		t.Fatalf("请求体里出现了凭据: %s", gotBody)
	}

	// Request 带 `json:"-"`，序列化时不能带出凭据。
	raw, err := json.Marshal(request)
	if err != nil {
		t.Fatalf("序列化 Request 失败: %v", err)
	}
	if strings.Contains(string(raw), token) {
		t.Fatalf("Request 序列化后带出了凭据: %s", raw)
	}

	// 空 token 不发 Authorization 头：部分网关见到空头直接 401。
	request.AuthToken = ""
	if _, _, callErr := Completion(context.Background(), server.Client(), server.URL, request, 2*time.Second, nil); callErr != nil {
		t.Fatalf("无鉴权请求失败: %v", callErr)
	}
	if gotAuth != "" {
		t.Fatalf("空 token 时不该发 Authorization，实际 %q", gotAuth)
	}
}
