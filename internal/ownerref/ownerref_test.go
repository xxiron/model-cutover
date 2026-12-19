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

package ownerref

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// TestControlledBy 覆盖归属判断的四种情况。
func TestControlledBy(t *testing.T) {
	isController := true
	notController := false
	ownerUID := types.UID("uid-owner")

	references := []metav1.OwnerReference{
		{UID: types.UID("uid-other"), Controller: &isController},
		{UID: ownerUID, Controller: &isController},
	}

	if !ControlledBy(references, ownerUID) {
		t.Fatal("UID 匹配且 controller=true 时应判为本 CR 所有")
	}
	if ControlledBy(references, types.UID("uid-missing")) {
		t.Fatal("没有匹配 UID 时不应判为本 CR 所有")
	}
	if ControlledBy(references, "") {
		t.Fatal("没有 owner UID 时不能接管对象")
	}

	withoutController := []metav1.OwnerReference{{UID: ownerUID}}
	if ControlledBy(withoutController, ownerUID) {
		t.Fatal("缺少 controller 标记的引用不算归属")
	}

	nonController := []metav1.OwnerReference{{UID: ownerUID, Controller: &notController}}
	if ControlledBy(nonController, ownerUID) {
		t.Fatal("controller=false 的引用不算归属")
	}
}
