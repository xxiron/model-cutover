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

package accept

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/xxiron/model-cutover/api/v1alpha1"
)

// startServer 启动一个假的 OpenAI 兼容服务，并把地址拆成 IP + 端口。
func startServer(t *testing.T, handler http.Handler) (ip string, port int32) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	host, portText, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatalf("解析监听地址失败: %v", err)
	}
	parsedPort, err := strconv.ParseInt(portText, 10, 32)
	if err != nil {
		t.Fatalf("解析端口失败: %v", err)
	}
	return host, int32(parsedPort)
}

// chatHandler 返回一个总是生成固定内容的 chat 响应。
func chatHandler(content string) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(writer).Encode(map[string]any{
				"data": []map[string]string{{"id": "demo-model"}},
			})
		case v1alpha1.InferencePathChatCompletions:
			_ = json.NewEncoder(writer).Encode(map[string]any{
				"choices": []map[string]any{{
					"message": map[string]string{"content": content},
				}},
			})
		default:
			http.NotFound(writer, request)
		}
	})
}

// testTarget 返回指向本地假服务的验收目标。
func testTarget(ip string, port int32) Target {
	return Target{Namespace: "default", PodIP: ip, Port: port}
}

// testConfig 返回默认验收配置。
func testConfig() Config {
	return Config{
		Path:  v1alpha1.InferencePathChatCompletions,
		Model: "demo-model",
	}
}

// TestVerifyPassesWithRealGeneration 验证有实际生成内容才算通过。
func TestVerifyPassesWithRealGeneration(t *testing.T) {
	ip, port := startServer(t, chatHandler("hello"))
	verifier := &HTTPVerifier{}

	verdict := verifier.Verify(context.Background(), testTarget(ip, port), testConfig())
	if !verdict.Accepted {
		t.Fatalf("应通过验收，实际 %+v", verdict)
	}
	if verdict.Model != "demo-model" {
		t.Fatalf("模型 id 应为 demo-model，实际 %q", verdict.Model)
	}
}

// TestVerifyRejectsEmptyGeneration 验证 200 但空生成不算成功。
func TestVerifyRejectsEmptyGeneration(t *testing.T) {
	ip, port := startServer(t, chatHandler(""))
	verifier := &HTTPVerifier{}

	verdict := verifier.Verify(context.Background(), testTarget(ip, port), testConfig())
	if verdict.Accepted {
		t.Fatal("空生成不应通过")
	}
	if verdict.Failure != FailureEmptyGeneration {
		t.Fatalf("期望空生成分类，实际 %q", verdict.Failure)
	}
}

// TestVerifyRejectsUnauthorized 验证鉴权失败单独分类。
func TestVerifyRejectsUnauthorized(t *testing.T) {
	handler := http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusUnauthorized)
	})
	ip, port := startServer(t, handler)
	verifier := &HTTPVerifier{}

	verdict := verifier.Verify(context.Background(), testTarget(ip, port), testConfig())
	if verdict.Failure != FailureAuthRejected {
		t.Fatalf("期望鉴权失败分类，实际 %q（%s）", verdict.Failure, verdict.Detail)
	}
}

// TestVerifyRejectsUnreachable 验证网络不通单独分类，不把「没测到」当成功。
func TestVerifyRejectsUnreachable(t *testing.T) {
	// 关闭监听后端口不可达。
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("监听失败: %v", err)
	}
	address := listener.Addr().(*net.TCPAddr)
	_ = listener.Close()

	verifier := &HTTPVerifier{}
	verdict := verifier.Verify(context.Background(), testTarget("127.0.0.1", int32(address.Port)), testConfig())
	if verdict.Failure != FailureUnreachable {
		t.Fatalf("期望不可达分类，实际 %q（%s）", verdict.Failure, verdict.Detail)
	}
}

// TestVerifyRejectsPodWithoutIP 验证没有 IP 时等待下一轮而不是判失败。
func TestVerifyRejectsPodWithoutIP(t *testing.T) {
	verifier := &HTTPVerifier{}
	verdict := verifier.Verify(context.Background(), testTarget("", 8000), testConfig())
	if verdict.Failure != FailurePodIPMissing {
		t.Fatalf("期望 PodIPMissing，实际 %q", verdict.Failure)
	}
}

// TestVerifyDiscoversSingleModel 验证未显式配置模型时唯一发现。
func TestVerifyDiscoversSingleModel(t *testing.T) {
	ip, port := startServer(t, chatHandler("hello"))
	verifier := &HTTPVerifier{}

	config := testConfig()
	config.Model = ""
	verdict := verifier.Verify(context.Background(), testTarget(ip, port), config)
	if !verdict.Accepted {
		t.Fatalf("唯一模型时应通过，实际 %+v", verdict)
	}
}

// TestVerifyRejectsMultipleModels 验证多个模型 id 视为配置错误。
func TestVerifyRejectsMultipleModels(t *testing.T) {
	handler := http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/v1/models" {
			_ = json.NewEncoder(writer).Encode(map[string]any{
				"data": []map[string]string{{"id": "model-a"}, {"id": "model-b"}},
			})
			return
		}
		http.NotFound(writer, request)
	})
	ip, port := startServer(t, handler)
	verifier := &HTTPVerifier{}

	config := testConfig()
	config.Model = ""
	verdict := verifier.Verify(context.Background(), testTarget(ip, port), config)
	if verdict.Failure != FailureModelDiscoveryFailed {
		t.Fatalf("期望模型发现失败，实际 %q（%s）", verdict.Failure, verdict.Detail)
	}
}
