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

// Package v1alpha1 是 ModelCutover 的准入 webhook。
//
// 只有 validating，没有 mutating：模板清洗（移除派生标签、注入受管元数据）由控制器在
// 计算身份时完成，结果可重复，不需要落盘改写用户的 spec。
//
// rules 只拦主资源的 create/update，排除 status 子资源：failurePolicy 是 Fail 时，
// 拦住 status 会让控制器自己的写状态请求被拒，发布会全部冻结。
//
// 默认值不在 webhook 里填，全部写在 CRD schema。
package v1alpha1
