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
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/xxiron/model-cutover/api/v1alpha1"
)

// StatusStore 是 CR status 的唯一写入口。
//
// 决策产出的是一份完整的目标 status，由本类统一落盘：
//   - 用带乐观锁的 merge patch（MergeFromWithOptimisticLock）只发送差异字段，
//     同时携带 resourceVersion 防止静默覆盖并发写入；
//   - 409 冲突时经直读 apiserver 的 Reader 重读最新对象并按指数退避重试，
//     不靠比较时间戳仲裁；
//   - 与 MaxConcurrentReconciles=1 配合串行化本实例写入，策略判断全部留在 Decide 里。
type StatusStore struct {
	Client client.Client

	// Reader 用于 409 冲突后的重读，必须是直读 apiserver 的 reader；
	// 为 nil 时退回 Client（单测的 fake client 没有缓存，行为等价）。
	Reader client.Reader

	// OnWrite 是 status 写入的旁路观察点，指标用。回调不能返回错误、不能改状态。
	OnWrite func(err error)
}

// Get 读取当前对象。NotFound 原样返回，由调用方处理。
func (s *StatusStore) Get(ctx context.Context, key types.NamespacedName) (*v1alpha1.ModelCutover, error) {
	modelCutover := &v1alpha1.ModelCutover{}
	if err := s.Client.Get(ctx, key, modelCutover); err != nil {
		return nil, err
	}
	return modelCutover, nil
}

// Apply 把目标 status 落盘。
//
// 调用方传进来的 desired 是「完整目标状态」，本函数只负责把它与最新对象做 diff 后 patch。
// 因为 status 只有本类一个写入口，整份替换不会丢并行计算：同一时刻只有一个调谐在写它。
func (s *StatusStore) Apply(
	ctx context.Context,
	key types.NamespacedName,
	desired v1alpha1.ModelCutoverStatus,
) (err error) {
	defer func() { s.notifyWrite(err) }()

	const maxAttempts = 5
	var lastErr error
	for attempt := range maxAttempts {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return fmt.Errorf("StatusStore.Apply: %w", ctx.Err())
			case <-time.After(conflictBackoff(attempt)):
			}
		}

		current := &v1alpha1.ModelCutover{}
		if err := s.reader().Get(ctx, key, current); err != nil {
			return fmt.Errorf("StatusStore.Apply: 读取对象失败: %w", err)
		}

		base := current.DeepCopy()
		current.Status = desired
		if err := s.Client.Status().Patch(
			ctx,
			current,
			client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}),
		); err != nil {
			if errors.IsConflict(err) {
				lastErr = err
				continue
			}
			return fmt.Errorf("StatusStore.Apply: patch status 失败: %w", err)
		}
		return nil
	}
	return fmt.Errorf("StatusStore.Apply: %d 次尝试后仍然冲突: %w", maxAttempts, lastErr)
}

// notifyWrite 调用一次观察回调。
func (s *StatusStore) notifyWrite(err error) {
	if s.OnWrite != nil {
		s.OnWrite(err)
	}
}

// reader 返回重读用的 client。
func (s *StatusStore) reader() client.Reader {
	if s.Reader != nil {
		return s.Reader
	}
	return s.Client
}

// conflictBackoff 是 409 重试之间的退避：10ms 起、每次翻倍、封顶 100ms。
func conflictBackoff(attempt int) time.Duration {
	backoff := 10 * time.Millisecond << uint(attempt-1)
	if backoff > 100*time.Millisecond || backoff <= 0 {
		backoff = 100 * time.Millisecond
	}
	return backoff
}
