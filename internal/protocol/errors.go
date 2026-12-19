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
	"errors"
	"fmt"
	"net"
)

// ErrorKind 区分失败的来源。
type ErrorKind int

const (
	// ErrTransport：连接建立失败、连接被拒、DNS/TLS 错误，或连接中途断掉。
	ErrTransport ErrorKind = iota
	// ErrTimeout：请求在单次超时内未收到完整响应。
	ErrTimeout
	// ErrStatus：收到非 200 响应（含 4xx 与 5xx）。
	ErrStatus
	// ErrResponse：请求未能构造，或 200 响应体无法按预期协议结构解析。
	ErrResponse
	// ErrCanceled：父上下文取消，不属于被测目标本身的故障。
	ErrCanceled
)

// Error 是一次协议交互失败的分类结果。Kind 决定失败来源，Msg 写 Event 用，
// StatusCode 让调用方区分鉴权失败（401/403）与模型/请求错误（4xx）。
type Error struct {
	Kind       ErrorKind
	StatusCode int
	Msg        string
	Err        error
}

func (e *Error) Error() string {
	switch {
	case e.Msg == "" && e.Err == nil:
		return "交互失败"
	case e.Err == nil:
		return e.Msg
	case e.Msg == "":
		return e.Err.Error()
	default:
		return fmt.Sprintf("%s：%v", e.Msg, e.Err)
	}
}

func (e *Error) Unwrap() error { return e.Err }

// Classify 把 HTTP 层的错误分成调用方需要区分的几类：
//   - 连接建立失败 / 被拒 / DNS / TLS，以及连接中途断掉 -> 传输层失败；
//   - 响应超时 -> 超时；
//   - 父上下文取消 -> 什么都不算。
func Classify(ctx context.Context, err error) *Error {
	if ctx.Err() != nil {
		return &Error{Kind: ErrCanceled, Msg: "上下文已取消", Err: err}
	}

	// dial 阶段的错误都算连接建立失败，包括 dial timeout：那不是「响应慢」，
	// 是根本没连上。连接建立失败属于传输层。
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "dial" {
		return &Error{Kind: ErrTransport, Msg: "连接建立失败", Err: err}
	}

	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return &Error{Kind: ErrTimeout, Msg: "响应超时", Err: err}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return &Error{Kind: ErrTimeout, Msg: "响应超时", Err: err}
	}

	// 其余能走到这里的错误都发生在连接层（对端断开、TLS 握手失败等）。
	return &Error{Kind: ErrTransport, Msg: "连接中断", Err: err}
}
