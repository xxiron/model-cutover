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

package controller

import (
	"context"
	"errors"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/xxiron/model-cutover/api/v1alpha1"
)

// TestStatusStoreApplyCarriesOptimisticLockAndRetriesConflict 验证 status 写入携带乐观锁并在 409 冲突时经直读 Reader 重试。
func TestStatusStoreApplyCarriesOptimisticLockAndRetriesConflict(t *testing.T) {
	scheme := newTestScheme()
	cr := testCR()
	cr.ResourceVersion = "10"

	var (
		patchCalls         int
		readerCalls        int
		callbackResults    []error
		sawResourceVersion bool
	)

	baseClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&v1alpha1.ModelCutover{}).
		WithObjects(cr).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(
				ctx context.Context,
				apiClient client.Client,
				subResourceName string,
				obj client.Object,
				patch client.Patch,
				opts ...client.SubResourcePatchOption,
			) error {
				patchCalls++
				data, err := patch.Data(obj)
				if err != nil {
					return err
				}
				if strings.Contains(string(data), `"resourceVersion"`) {
					sawResourceVersion = true
				}
				if patchCalls <= 2 {
					return apierrors.NewConflict(
						schema.GroupResource{Group: v1alpha1.GroupVersion.Group, Resource: "modelcutovers"},
						obj.GetName(),
						errors.New("simulated concurrent status update"),
					)
				}
				return apiClient.Status().Patch(ctx, obj, patch, opts...)
			},
		}).
		Build()

	countingReader := &countingReaderClient{
		Client: baseClient,
		onGet:  func() { readerCalls++ },
	}

	store := &StatusStore{
		Client:  baseClient,
		Reader:  countingReader,
		OnWrite: func(err error) { callbackResults = append(callbackResults, err) },
	}

	key := types.NamespacedName{Namespace: cr.Namespace, Name: cr.Name}
	desired := v1alpha1.ModelCutoverStatus{
		Phase:  v1alpha1.PhaseReady,
		Reason: v1alpha1.ReasonUpToDate,
	}

	if err := store.Apply(context.Background(), key, desired); err != nil {
		t.Fatalf("409 冲突重试应当成功，实际失败: %v", err)
	}
	if !sawResourceVersion {
		t.Fatal("status patch 必须携带 resourceVersion 乐观锁")
	}
	if patchCalls != 3 {
		t.Fatalf("期望 3 次 patch 尝试（2 次冲突 + 1 次成功），实际 %d 次", patchCalls)
	}
	if readerCalls != 3 {
		t.Fatalf("期望 3 次直读 Reader Get 调用，实际 %d 次", readerCalls)
	}
	if len(callbackResults) != 1 || callbackResults[0] != nil {
		t.Fatalf("期望单次 nil OnWrite 回调，实际 %v", callbackResults)
	}

	stored := &v1alpha1.ModelCutover{}
	if err := baseClient.Get(context.Background(), key, stored); err != nil {
		t.Fatalf("回读对象失败: %v", err)
	}
	if stored.Status.Phase != v1alpha1.PhaseReady || stored.Status.Reason != v1alpha1.ReasonUpToDate {
		t.Fatalf("落盘 status 与期望不符: %+v", stored.Status)
	}
}

// TestStatusStoreApplyStopsImmediatelyOnNonConflictError 验证非 409 错误立即返回、不做无效重试。
func TestStatusStoreApplyStopsImmediatelyOnNonConflictError(t *testing.T) {
	scheme := newTestScheme()
	cr := testCR()

	var (
		patchCalls int
		onWriteErr error
	)
	baseClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&v1alpha1.ModelCutover{}).
		WithObjects(cr).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(
				_ context.Context,
				_ client.Client,
				_ string,
				_ client.Object,
				_ client.Patch,
				_ ...client.SubResourcePatchOption,
			) error {
				patchCalls++
				return apierrors.NewForbidden(
					schema.GroupResource{Group: v1alpha1.GroupVersion.Group, Resource: "modelcutovers"},
					cr.Name,
					errors.New("rbac denied"),
				)
			},
		}).
		Build()

	store := &StatusStore{
		Client:  baseClient,
		Reader:  baseClient,
		OnWrite: func(err error) { onWriteErr = err },
	}

	key := types.NamespacedName{Namespace: cr.Namespace, Name: cr.Name}
	err := store.Apply(context.Background(), key, v1alpha1.ModelCutoverStatus{Phase: v1alpha1.PhaseUpdating})
	if err == nil {
		t.Fatal("Forbidden 错误应当返回失败")
	}
	if patchCalls != 1 {
		t.Fatalf("非冲突错误不应重试，实际尝试 %d 次", patchCalls)
	}
	if onWriteErr == nil {
		t.Fatal("OnWrite 应当观察到写入失败")
	}
}

// TestStatusStoreApplyFailsAfterExhaustingConflictRetries 验证连续 5 次 409 冲突后返回错误。
func TestStatusStoreApplyFailsAfterExhaustingConflictRetries(t *testing.T) {
	scheme := newTestScheme()
	cr := testCR()

	var patchCalls int
	baseClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&v1alpha1.ModelCutover{}).
		WithObjects(cr).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(
				_ context.Context,
				_ client.Client,
				_ string,
				obj client.Object,
				_ client.Patch,
				_ ...client.SubResourcePatchOption,
			) error {
				patchCalls++
				return apierrors.NewConflict(
					schema.GroupResource{Group: v1alpha1.GroupVersion.Group, Resource: "modelcutovers"},
					obj.GetName(),
					errors.New("persistent conflict"),
				)
			},
		}).
		Build()

	store := &StatusStore{Client: baseClient, Reader: baseClient}
	key := types.NamespacedName{Namespace: cr.Namespace, Name: cr.Name}
	err := store.Apply(context.Background(), key, v1alpha1.ModelCutoverStatus{Phase: v1alpha1.PhaseUpdating})
	if err == nil {
		t.Fatal("耗尽冲突重试次数后应当返回错误")
	}
	if patchCalls != 5 {
		t.Fatalf("期望尝试 5 次，实际 %d 次", patchCalls)
	}
}

// countingReaderClient 包装 Client 并统计直读 Get 调用次数。
type countingReaderClient struct {
	client.Client
	onGet func()
}

func (r *countingReaderClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if r.onGet != nil {
		r.onGet()
	}
	return r.Client.Get(ctx, key, obj, opts...)
}
