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
	stderrors "errors"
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

func TestStatusStoreApplyCarriesOptimisticLockAndRetriesConflict(t *testing.T) {
	scheme := newTestScheme()
	cr := testCR()
	cr.ResourceVersion = "10"

	var (
		patchCalls      int
		readerCalls     int
		callbackResults []error
		sawRVInPatch    bool
	)

	baseClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&v1alpha1.ModelCutover{}).
		WithObjects(cr).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(
				ctx context.Context,
				c client.Client,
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
					sawRVInPatch = true
				}
				if patchCalls <= 2 {
					return apierrors.NewConflict(
						schema.GroupResource{Group: v1alpha1.GroupVersion.Group, Resource: "modelcutovers"},
						obj.GetName(),
						stderrors.New("simulated concurrent status update"),
					)
				}
				return c.Status().Patch(ctx, obj, patch, opts...)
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
		t.Fatalf("expected conflict retry to succeed, got %v", err)
	}
	if !sawRVInPatch {
		t.Fatalf("expected status patch to carry resourceVersion optimistic lock")
	}
	if patchCalls != 3 {
		t.Fatalf("expected 3 patch attempts (2 conflicts + 1 success), got %d", patchCalls)
	}
	if readerCalls != 3 {
		t.Fatalf("expected 3 uncached reader Get calls, got %d", readerCalls)
	}
	if len(callbackResults) != 1 || callbackResults[0] != nil {
		t.Fatalf("expected single nil OnWrite callback, got %v", callbackResults)
	}

	stored := &v1alpha1.ModelCutover{}
	if err := baseClient.Get(context.Background(), key, stored); err != nil {
		t.Fatalf("read back failed: %v", err)
	}
	if stored.Status.Phase != v1alpha1.PhaseReady || stored.Status.Reason != v1alpha1.ReasonUpToDate {
		t.Fatalf("unexpected persisted status: %+v", stored.Status)
	}
}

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
					stderrors.New("rbac denied"),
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
		t.Fatalf("expected error on forbidden patch")
	}
	if patchCalls != 1 {
		t.Fatalf("non-conflict error should not retry, got %d attempts", patchCalls)
	}
	if onWriteErr == nil {
		t.Fatalf("expected OnWrite to observe patch error")
	}
}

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
					stderrors.New("persistent conflict"),
				)
			},
		}).
		Build()

	store := &StatusStore{Client: baseClient, Reader: baseClient}
	key := types.NamespacedName{Namespace: cr.Namespace, Name: cr.Name}
	err := store.Apply(context.Background(), key, v1alpha1.ModelCutoverStatus{Phase: v1alpha1.PhaseUpdating})
	if err == nil {
		t.Fatalf("expected error after exhausting retries")
	}
	if patchCalls != 5 {
		t.Fatalf("expected 5 conflict attempts, got %d", patchCalls)
	}
}

type countingReaderClient struct {
	client.Client
	onGet func()
}

func (c *countingReaderClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if c.onGet != nil {
		c.onGet()
	}
	return c.Client.Get(ctx, key, obj, opts...)
}
