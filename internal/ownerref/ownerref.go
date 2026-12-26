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

// Package ownerref 提供 ownerReference 归属判断的唯一实现。
//
// Service、Deployment 与控制器三处都要回答「这个对象是不是本 CR 管的」，
// 三份各写一遍就会出现「一边比 UID、一边比名字」的口径分裂。归属只认
// controller ownerReference 的 UID：CR 删了重建时 UID 会变，名字不变。
package ownerref

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/xxiron/model-cutover/api/v1alpha1"
)

// ControllerRef 构造指向本 ModelCutover 的 controller OwnerReference。
func ControllerRef(crName string, ownerUID types.UID) metav1.OwnerReference {
	return metav1.OwnerReference{
		APIVersion:         v1alpha1.GroupVersion.String(),
		Kind:               "ModelCutover",
		Name:               crName,
		UID:                ownerUID,
		Controller:         new(true),
		BlockOwnerDeletion: new(true),
	}
}

// ControlledBy 判断 references 里是否有 controller=本 CR UID 的引用。
//
// ownerUID 为空时返回 false：宁可把对象判成别人的，也不能在没有身份的情况下接管。
func ControlledBy(references []metav1.OwnerReference, ownerUID types.UID) bool {
	if ownerUID == "" {
		return false
	}
	for _, reference := range references {
		if reference.UID != ownerUID {
			continue
		}
		if reference.Controller != nil && *reference.Controller {
			return true
		}
	}
	return false
}
