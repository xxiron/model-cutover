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
	"sync"

	"k8s.io/apimachinery/pkg/types"

	"github.com/xxiron/model-cutover/internal/accept"
	"github.com/xxiron/model-cutover/internal/workload"
)

// acceptanceEvidence 是一条验收证据。
//
// 它只活在内存里：控制器重启后重新验收，不为几条短请求建设持久化进度库。
// 结论绑定 Pod UID、容器 ID 与重启次数，任意一项变化即作废旧结论。
type acceptanceEvidence struct {
	crUID        types.UID
	release      string
	containerID  string
	restartCount int32
	verdict      accept.Verdict
}

// acceptanceCache 是验收证据的内存缓存。
type acceptanceCache struct {
	mutex   sync.Mutex
	entries map[types.UID]acceptanceEvidence
}

// newAcceptanceCache 构造一份空缓存。
func newAcceptanceCache() *acceptanceCache {
	return &acceptanceCache{entries: map[types.UID]acceptanceEvidence{}}
}

// get 返回仍然有效的验收结论。
func (c *acceptanceCache) get(release string, pod workload.Pod) (accept.Verdict, bool) {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	evidence, ok := c.entries[pod.UID]
	if !ok {
		return accept.Verdict{}, false
	}
	if evidence.release != release ||
		evidence.containerID != pod.ContainerID ||
		evidence.restartCount != pod.RestartCount {
		return accept.Verdict{}, false
	}
	return evidence.verdict, true
}

// put 记录一条验收结论。
//
// 「Pod 还没有 IP」是瞬时状态，不缓存：缓存会让下一轮继续用旧结论，
// 而 Pod 可能已经有 IP 了。
func (c *acceptanceCache) put(crUID types.UID, release string, pod workload.Pod, verdict accept.Verdict) {
	if verdict.Failure == accept.FailurePodIPMissing {
		return
	}

	c.mutex.Lock()
	defer c.mutex.Unlock()
	c.entries[pod.UID] = acceptanceEvidence{
		crUID:        crUID,
		release:      release,
		containerID:  pod.ContainerID,
		restartCount: pod.RestartCount,
		verdict:      verdict,
	}
}

// prune 丢弃当前 CR 下已经不在现场的 Pod 证据，避免缓存随发布次数无限增长，
// 同时不影响同一控制器管理的其他 ModelCutover CR 的缓存条目。
func (c *acceptanceCache) prune(crUID types.UID, deployments []DeploymentView) {
	alive := map[types.UID]struct{}{}
	for _, deployment := range deployments {
		for _, pod := range deployment.Pods {
			alive[pod.UID] = struct{}{}
		}
	}

	c.mutex.Lock()
	defer c.mutex.Unlock()
	for uid, evidence := range c.entries {
		if evidence.crUID != crUID {
			continue
		}
		if _, ok := alive[uid]; !ok {
			delete(c.entries, uid)
		}
	}
}
