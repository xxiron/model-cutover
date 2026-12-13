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

// Package controller 实现 ModelCutover 的调谐循环。
//
// 每轮固定三步，对应三个函数，不建立额外的框架：
//
//	Observe  读取 CR、Deployment、Pod、Service、EndpointSlice，并获取验收结果；
//	Decide   纯函数：根据现场与三组持久化记录决定下一步，最多产出一个资源动作；
//	Apply    校验前置条件后执行幂等操作，等待下一轮重新观察。
//
// 决策不直接调用 Kubernetes Client 或 HTTP：它只读 snapshot 与注入的时钟，
// 因此可以脱离集群做表驱动测试。
package controller
