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

// Package clock 是控制器唯一的时间注入点。
//
// 发布期限、恢复期限、收尾期限、传播等待、验收超时都从这里的 Clock 取时间。
// envtest 里换成可以手动快进的假时钟；否则一条「发布期限到期」的用例要真等半小时，
// 表驱动覆盖全部分支根本跑不完。
package clock

import "time"

// Clock 是 Reconciler 及其子组件唯一允许的时间来源。
type Clock interface {
	// Now 返回当前时刻。
	Now() time.Time
}

// Real 是生产环境的实现，直接包装 time.Now。
type Real struct{}

// Now 实现 Clock。
func (Real) Now() time.Time { return time.Now() }

// Now 返回注入时钟的当前时刻；c 为 nil 时退回系统时钟。
func Now(c Clock) time.Time {
	if c != nil {
		return c.Now()
	}
	return (Real{}).Now()
}
