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
	"net"
	"net/http"
	"time"
)

// defaultMaxConnections 是调用方没有指定并发上限时的空闲连接数。
const defaultMaxConnections = 4

// NewClient 造一个受控的 HTTP client：
//   - 直连目标地址，禁用 proxy（不能继承环境变量里的 HTTP_PROXY，否则探测会打到代理上）；
//   - 禁重定向，3xx 按非 200 判失败，不跟到别的地址；
//   - 有超时：client.Timeout 兜底，每次请求的 context 再按单次超时收紧。
//
// 每次调用都新建 client，不复用全局实例：超时随调用方场景不同，缓存在 client 上会串。
func NewClient(timeout time.Duration, maxConns int) *http.Client {
	dialer := &net.Dialer{
		Timeout:   timeout,
		KeepAlive: 30 * time.Second,
	}
	if maxConns <= 0 {
		maxConns = defaultMaxConnections
	}
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			// nil 表示不走 proxy；不能用 http.DefaultTransport，它会读环境变量。
			Proxy:               nil,
			DialContext:         dialer.DialContext,
			ForceAttemptHTTP2:   false,
			MaxIdleConnsPerHost: maxConns,
			IdleConnTimeout:     30 * time.Second,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}
