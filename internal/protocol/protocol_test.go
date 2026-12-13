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

// BuildBody 的两条路径字段名不一样，这是 OpenAI 兼容协议里最容易写错的地方：
// chat 用 messages，completions 用 prompt。两条都要覆盖。
func TestBuildBodyUsesPathSpecificField(t *testing.T) {
	chat, err := BuildBody(Request{
		Path:      v1alpha1.InferencePathChatCompletions,
		Model:     "qwen2.5-0.5b",
		Prompt:    "hi",
		MaxTokens: 1,
	})
	if err != nil {
		t.Fatalf("构造 chat 请求体失败: %v", err)
	}
	var chatBody map[string]any
	if err := json.Unmarshal(chat, &chatBody); err != nil {
		t.Fatalf("chat 请求体不是 JSON: %v", err)
	}
	if _, ok := chatBody["messages"]; !ok {
		t.Fatalf("chat 请求体缺 messages: %s", chat)
	}
	if _, ok := chatBody["prompt"]; ok {
		t.Fatalf("chat 请求体不该有 prompt: %s", chat)
	}
	if chatBody["stream"] != false {
		t.Fatalf("stream 必须是 false（首字节当 TTFT 的前提）: %s", chat)
	}
	if chatBody["max_tokens"] != float64(1) {
		t.Fatalf("max_tokens = %v，应为 1", chatBody["max_tokens"])
	}

	comp, err := BuildBody(Request{
		Path:      v1alpha1.InferencePathCompletions,
		Model:     "qwen2.5-0.5b",
		Prompt:    "hi",
		MaxTokens: 1,
	})
	if err != nil {
		t.Fatalf("构造 completions 请求体失败: %v", err)
	}
	var compBody map[string]any
	if err := json.Unmarshal(comp, &compBody); err != nil {
		t.Fatalf("completions 请求体不是 JSON: %v", err)
	}
	if _, ok := compBody["prompt"]; !ok {
		t.Fatalf("completions 请求体缺 prompt: %s", comp)
	}
	if _, ok := compBody["messages"]; ok {
		t.Fatalf("completions 请求体不该有 messages: %s", comp)
	}
}

// HasToken 要能认出四种「有 token」的形态，否则把合法实现误判成空响应。
func TestHasTokenAcceptsEveryTokenShape(t *testing.T) {
	cases := []struct {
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

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := HasToken(c.path, []byte(c.body)); got != c.want {
				t.Fatalf("HasToken = %v，应为 %v（body=%s）", got, c.want, c.body)
			}
		})
	}
}

// ModelIDs 只负责取列表：空列表要报错（后面无法判断），多值原样返回，
// 「多值该用哪个」由调用方带着 spec 上下文决定。
func TestModelIDs(t *testing.T) {
	cases := []struct {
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

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(c.status)
				_, _ = w.Write([]byte(c.body))
			}))
			defer srv.Close()

			ids, perr := ModelIDs(context.Background(), srv.Client(), srv.URL, 2*time.Second, "")
			if c.wantErr {
				if perr == nil {
					t.Fatalf("应当失败，实际拿到 %v", ids)
				}
				return
			}
			if perr != nil {
				t.Fatalf("不该失败: %v", perr)
			}
			if len(ids) != len(c.want) {
				t.Fatalf("拿到 %v，应为 %v", ids, c.want)
			}
			for i := range ids {
				if ids[i] != c.want[i] {
					t.Fatalf("拿到 %v，应为 %v", ids, c.want)
				}
			}
		})
	}
}

// Completion 用注入的时钟算首字节延迟：假时钟每次前进 1ms，TTFT 就必须是 1ms。
// 直接用 time.Now 的话，envtest 快进假时钟时探测口径会和用例对不上。
func TestCompletionUsesInjectedClockForTTFT(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
	}))
	defer srv.Close()

	base := time.Date(2026, 11, 7, 12, 0, 0, 0, time.UTC)
	now := func() time.Time {
		base = base.Add(time.Millisecond)
		return base
	}

	body, ttft, perr := Completion(context.Background(), srv.Client(), srv.URL, Request{
		Path:      v1alpha1.InferencePathChatCompletions,
		Model:     "m1",
		Prompt:    "hi",
		MaxTokens: 1,
	}, 2*time.Second, now)
	if perr != nil {
		t.Fatalf("请求失败: %v", perr)
	}
	if !HasToken(v1alpha1.InferencePathChatCompletions, body) {
		t.Fatal("响应里应有 token")
	}
	if ttft != time.Millisecond {
		t.Fatalf("TTFT = %v，应为 1ms（时钟是注入的）", ttft)
	}
}

// 非 200 / 连接失败要分到对的类别上，调用方据此区分不可达与鉴权失败。
func TestCompletionClassifiesFailures(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	_, _, perr := Completion(context.Background(), srv.Client(), srv.URL, Request{
		Path:      v1alpha1.InferencePathChatCompletions,
		Model:     "m1",
		Prompt:    "hi",
		MaxTokens: 1,
	}, 2*time.Second, nil)
	if perr == nil || perr.Kind != ErrStatus {
		t.Fatalf("5xx 应归为 ErrStatus，实际 %+v", perr)
	}

	// 关掉的端口：连接被拒，归传输层。
	closed := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	addr := closed.URL
	closed.Close()

	_, _, perr = Completion(context.Background(), http.DefaultClient, addr, Request{
		Path: v1alpha1.InferencePathChatCompletions, Model: "m1", Prompt: "hi", MaxTokens: 1,
	}, time.Second, nil)
	if perr == nil || perr.Kind != ErrTransport {
		t.Fatalf("连不上应归为 ErrTransport，实际 %+v", perr)
	}

	// 已取消的父上下文：什么都不算。
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, perr = Completion(cctx, srv.Client(), srv.URL, Request{
		Path: v1alpha1.InferencePathChatCompletions, Model: "m1", Prompt: "hi", MaxTokens: 1,
	}, 2*time.Second, nil)
	if perr == nil || perr.Kind != ErrCanceled {
		t.Fatalf("取消应归为 ErrCanceled，实际 %+v", perr)
	}
}

// 协议层的职责边界：只有本包可以出现 OpenAI 协议的字面量。
//
// 这条断言是「适配层没被绕过」的机械化检查：accept / controller 里再出现
// /v1/chat/completions 或 choices 解析，就说明有人又写了一份协议实现，
// 下次改协议会有两处不一致。
func TestOnlyProtocolPackageKnowsOpenAILiterals(t *testing.T) {
	root := filepath.Join("..", "..", "internal")
	// 只查带引号的字面量：注释里提到路径不算越界，真正会犯的错是新写一份
	// URL 拼接或 JSON 字段解析。
	forbidden := []string{
		`"/v1/chat/completions"`,
		`"/v1/completions"`,
		`"/v1/models"`,
		`"choices"`,
		`"max_tokens"`,
	}
	siblings := []string{"accept", "controller", "traffic", "workload", "webhook", "identity"}

	for _, pkg := range siblings {
		dir := filepath.Join(root, pkg)
		err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") {
				return err
			}
			if strings.HasSuffix(path, "_test.go") {
				return nil
			}
			body, rerr := os.ReadFile(path)
			if rerr != nil {
				return rerr
			}
			text := string(body)
			for _, f := range forbidden {
				if strings.Contains(text, f) {
					t.Errorf("%s 里出现了协议字面量 %q，应改为调用 internal/protocol", path, f)
				}
			}
			return nil
		})
		if err != nil && !os.IsNotExist(err) {
			t.Fatalf("扫描 %s 失败: %v", dir, err)
		}
	}
}

// 凭据只进 Authorization 头，不进请求体、不进错误信息、不进 fmt 输出
// （方案 3.2：不把凭据写入 status 或日志）。
func TestAuthTokenGoesOnlyInHeader(t *testing.T) {
	const token = "s3cret-token"

	var gotAuth, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		buf := make([]byte, 512)
		n, _ := r.Body.Read(buf)
		gotBody = string(buf[:n])
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
	}))
	defer srv.Close()

	req := Request{
		Path:      v1alpha1.InferencePathChatCompletions,
		Model:     "m1",
		Prompt:    "hi",
		MaxTokens: 1,
		AuthToken: token,
	}
	if _, _, perr := Completion(context.Background(), srv.Client(), srv.URL, req, 2*time.Second, nil); perr != nil {
		t.Fatalf("请求失败: %v", perr)
	}

	if gotAuth != "Bearer "+token {
		t.Fatalf("Authorization = %q，应为 Bearer %s", gotAuth, token)
	}
	if strings.Contains(gotBody, token) {
		t.Fatalf("请求体里出现了凭据: %s", gotBody)
	}

	// Request 带 `json:"-"`，序列化时不能带出凭据。
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("序列化 Request 失败: %v", err)
	}
	if strings.Contains(string(raw), token) {
		t.Fatalf("Request 序列化后带出了凭据: %s", raw)
	}

	// 空 token 不发 Authorization 头：部分网关见到空头直接 401。
	req.AuthToken = ""
	if _, _, perr := Completion(context.Background(), srv.Client(), srv.URL, req, 2*time.Second, nil); perr != nil {
		t.Fatalf("无鉴权请求失败: %v", perr)
	}
	if gotAuth != "" {
		t.Fatalf("空 token 时不该发 Authorization，实际 %q", gotAuth)
	}
}
