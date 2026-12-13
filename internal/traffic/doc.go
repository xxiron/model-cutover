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

// Package traffic 管理稳定 Service。
//
// 只有一件事：让「客户端访问的地址」不随模型版本变化。因此 Service 的名字、ClusterIP 与
// 对外端口在首次创建后固定，只有 selector 的 release 值在切流时改写。
//
// 三个设计点：
//
//   - 不接后端时用保留 selector（ReservedRelease），不能用空 Map：空 selector 会选中所有 Pod，
//     语义正好相反；
//   - targetPort 固定写命名端口 http，各版本运行端口可以不同；
//   - 切流是否完成以 EndpointSlice 为准：目标端点数量达标且没有非目标端点接流。
//     传播等待的起点是持久化的切流时刻，控制器重启后仍从同一个起点继续等。
//
// 本包只写 Service，不写 status：切流时刻由调用方通过 StatusStore 落盘。
package traffic
