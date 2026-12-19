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

package auth

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/xxiron/model-cutover/api/v1alpha1"
	"github.com/xxiron/model-cutover/internal/clock"
)

// testScheme 返回注册了 corev1 的 scheme。
func testScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("注册内置类型失败: %v", err)
	}
	return scheme
}

// testSecret 构造一个包含 token 键的测试 Secret。
func testSecret(name, token string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "llm"},
		Data:       map[string][]byte{v1alpha1.AuthTokenKey: []byte(token)},
	}
}

// countingReader 统计 Get 调用次数，用于验证缓存命中。
type countingReader struct {
	client.Reader
	calls atomic.Int32
}

func (r *countingReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	r.calls.Add(1)
	return r.Reader.Get(ctx, key, obj, opts...)
}

// TestTokenSkipsWhenNoSecretRef 验证未配置 authSecretRef 时返回空串且不读集群。
func TestTokenSkipsWhenNoSecretRef(t *testing.T) {
	tokenSource := &FromSecret{Reader: fake.NewClientBuilder().WithScheme(testScheme(t)).Build()}
	token, err := tokenSource.Token(context.Background(), "llm", "")
	if err != nil {
		t.Fatalf("没配 Secret 时不该报错: %v", err)
	}
	if token != "" {
		t.Fatalf("没配 Secret 时应返回空串，实际 %q", token)
	}
}

// TestTokenReadsSecretAndCaches 验证正常读取 token 且在 TTL 内命中缓存。
func TestTokenReadsSecretAndCaches(t *testing.T) {
	fakeClock := clock.NewFake(time.Unix(1000, 0))
	fakeClient := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(testSecret("qwen-token", "s3cret")).Build()
	reader := &countingReader{Reader: fakeClient}
	tokenSource := &FromSecret{Reader: reader, TTL: time.Minute, Clock: fakeClock}

	for range 3 {
		token, err := tokenSource.Token(context.Background(), "llm", "qwen-token")
		if err != nil {
			t.Fatalf("读 token 失败: %v", err)
		}
		if token != "s3cret" {
			t.Fatalf("token = %q，应为 s3cret", token)
		}
	}
	if got := reader.calls.Load(); got != 1 {
		t.Fatalf("TTL 内应该只读一次 Secret，实际读了 %d 次", got)
	}

	// 过期后重新读。
	fakeClock.Advance(2 * time.Minute)
	if _, err := tokenSource.Token(context.Background(), "llm", "qwen-token"); err != nil {
		t.Fatalf("过期后读取失败: %v", err)
	}
	if got := reader.calls.Load(); got != 2 {
		t.Fatalf("TTL 过期后应重新读，实际 %d 次", got)
	}
}

// TestTokenReportsUnusableSecret 验证 Secret 不存在、键缺失或未注入 Reader 时均返回明确错误。
func TestTokenReportsUnusableSecret(t *testing.T) {
	t.Run("Secret 不存在", func(t *testing.T) {
		fakeClient := fake.NewClientBuilder().WithScheme(testScheme(t)).Build()
		tokenSource := &FromSecret{Reader: fakeClient}
		_, err := tokenSource.Token(context.Background(), "llm", "missing")
		if err == nil {
			t.Fatal("Secret 不存在时应当报错")
		}
		if !strings.Contains(err.Error(), "missing") {
			t.Fatalf("错误里应提到 Secret 名: %v", err)
		}
	})

	t.Run("没有 token 键", func(t *testing.T) {
		badSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "bad", Namespace: "llm"},
			Data:       map[string][]byte{"other": []byte("x")},
		}
		fakeClient := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(badSecret).Build()
		tokenSource := &FromSecret{Reader: fakeClient}
		_, err := tokenSource.Token(context.Background(), "llm", "bad")
		if err == nil {
			t.Fatal("缺 token 键时应当报错")
		}
		if !strings.Contains(err.Error(), v1alpha1.AuthTokenKey) {
			t.Fatalf("错误里应提到键名 %q: %v", v1alpha1.AuthTokenKey, err)
		}
	})

	t.Run("没注入 Reader", func(t *testing.T) {
		tokenSource := &FromSecret{}
		_, err := tokenSource.Token(context.Background(), "llm", "x")
		if err == nil || !strings.Contains(err.Error(), "Secret") {
			t.Fatalf("没注入 Reader 时应当报错，实际 %v", err)
		}
	})
}

// TestTokenDoesNotCacheEmptyValue 验证空 token 不被缓存，Secret 补写内容后立即生效。
func TestTokenDoesNotCacheEmptyValue(t *testing.T) {
	fakeClock := clock.NewFake(time.Unix(1000, 0))
	emptySecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "later", Namespace: "llm"},
		Data:       map[string][]byte{},
	}
	fakeClient := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(emptySecret).Build()
	tokenSource := &FromSecret{Reader: fakeClient, TTL: time.Minute, Clock: fakeClock}

	if _, err := tokenSource.Token(context.Background(), "llm", "later"); err == nil {
		t.Fatal("空值应当报错")
	}

	// 补上内容后立刻生效，不用等 TTL。
	var stored corev1.Secret
	if err := fakeClient.Get(context.Background(), client.ObjectKey{Namespace: "llm", Name: "later"}, &stored); err != nil {
		t.Fatalf("读 Secret 失败: %v", err)
	}
	if stored.Data == nil {
		stored.Data = map[string][]byte{}
	}
	stored.Data[v1alpha1.AuthTokenKey] = []byte("now-ready")
	if err := fakeClient.Update(context.Background(), &stored); err != nil {
		t.Fatalf("更新 Secret 失败: %v", err)
	}

	token, err := tokenSource.Token(context.Background(), "llm", "later")
	if err != nil {
		t.Fatalf("补上内容后应当成功: %v", err)
	}
	if token != "now-ready" {
		t.Fatalf("token = %q，应为 now-ready", token)
	}
}

var _ TokenSource = (*FromSecret)(nil)
