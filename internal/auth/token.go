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
	"fmt"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/xxiron/model-cutover/api/v1alpha1"
	"github.com/xxiron/model-cutover/internal/clock"
)

// TokenSource 按 namespace + Secret 名取 Bearer token。
//
// 名字为空表示这个 CR 没配鉴权，返回空串、不报错。
type TokenSource interface {
	Token(ctx context.Context, namespace, secretName string) (string, error)
}

// DefaultTTL 是 token 的缓存时长。
//
// 凭据是版本化 immutable Secret，内容不会原地轮换；缓存只是避免每轮调谐都读一次 Secret，
// 60 秒意味着新建的 Secret 最多一分钟后生效。
const DefaultTTL = 60 * time.Second

// FromSecret 从 Secret 的 token 键里取 Bearer token，带 TTL 缓存。
//
// Reader 要用直读 apiserver 的 reader（mgr.GetAPIReader），不要用带缓存的 Client：
// 用缓存就得为 Secret 建全量 informer，等于把集群里所有 Secret 都拉进内存，
// 为了一个 token 不值得。
type FromSecret struct {
	Reader client.Reader
	// TTL 是缓存时长，<=0 时用 DefaultTTL。
	TTL time.Duration
	// Clock 是注入的时钟，nil 时用 clock.Real{}。
	Clock clock.Clock

	mutex sync.Mutex
	cache map[types.NamespacedName]cacheEntry
}

type cacheEntry struct {
	token    string
	cachedAt time.Time
}

// Token 实现 TokenSource。
//
// 失败一律返回错误：调用方（验收）拿不到 token 就通不过鉴权，
// 静默返回空串会让问题变成「一直 401」而不是「Secret 读不到」。
func (s *FromSecret) Token(ctx context.Context, namespace, secretName string) (string, error) {
	if secretName == "" {
		return "", nil
	}
	if s.Reader == nil {
		return "", fmt.Errorf("auth: 没有注入 Secret 读取器，无法读取 %s/%s", namespace, secretName)
	}

	key := types.NamespacedName{Namespace: namespace, Name: secretName}
	now := s.now()

	s.mutex.Lock()
	if cached, ok := s.cache[key]; ok && now.Sub(cached.cachedAt) < s.ttl() {
		s.mutex.Unlock()
		return cached.token, nil
	}
	s.mutex.Unlock()

	var secret corev1.Secret
	if err := s.Reader.Get(ctx, key, &secret); err != nil {
		return "", fmt.Errorf("auth: 读取 Secret %s/%s 失败: %w", namespace, secretName, err)
	}

	token := string(secret.Data[v1alpha1.AuthTokenKey])
	// 空 token 不缓存成「成功」：Secret 可能是刚建出来还没写数据，
	// 缓存空值会让它一分钟后才生效。
	if token == "" {
		return "", fmt.Errorf("auth: Secret %s/%s 里没有 %q 键，或值为空",
			namespace, secretName, v1alpha1.AuthTokenKey)
	}

	s.mutex.Lock()
	if s.cache == nil {
		s.cache = map[types.NamespacedName]cacheEntry{}
	}
	s.cache[key] = cacheEntry{token: token, cachedAt: now}
	s.mutex.Unlock()

	return token, nil
}

func (s *FromSecret) ttl() time.Duration {
	if s.TTL <= 0 {
		return DefaultTTL
	}
	return s.TTL
}

func (s *FromSecret) now() time.Time {
	if s.Clock != nil {
		return s.Clock.Now()
	}
	return (clock.Real{}).Now()
}
