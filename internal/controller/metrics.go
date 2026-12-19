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
	"github.com/prometheus/client_golang/prometheus"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/xxiron/model-cutover/api/v1alpha1"
)

// 只保留四条旁路指标：发布耗时、恢复耗时、操作结果计数与 status 写入计数。
// 不新建度量框架，也不把可用性结论建立在控制面指标上。
var (
	rolloutDurationSeconds = prometheus.NewHistogram(prometheus.HistogramOpts{
		Name:    "modelcutover_rollout_duration_seconds",
		Help:    "从受理发布到提交稳定版本（或判定失败）的耗时。",
		Buckets: prometheus.ExponentialBuckets(30, 3, 6),
	})
	recoveryDurationSeconds = prometheus.NewHistogram(prometheus.HistogramOpts{
		Name:    "modelcutover_recovery_duration_seconds",
		Help:    "从锁定恢复到结束自动恢复的耗时。",
		Buckets: prometheus.ExponentialBuckets(30, 3, 6),
	})
	operationResultsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "modelcutover_operation_results_total",
		Help: "按结果统计的操作次数。",
	}, []string{"result"})
	statusWritesTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "modelcutover_status_writes_total",
		Help: "status 写入次数，按结果统计。",
	}, []string{"result"})
)

func init() {
	ctrlmetrics.Registry.MustRegister(
		rolloutDurationSeconds,
		recoveryDurationSeconds,
		operationResultsTotal,
		statusWritesTotal,
	)
}

// Metrics 是本控制器的指标打点入口。所有方法都是旁路：失败不影响业务。
type Metrics struct{}

// observe 在决策执行成功后打点。
func (m *Metrics) observe(snapshot Snapshot, decision Decision) {
	if m == nil {
		return
	}

	switch decision.Action.Kind {
	case ActionCommitStable:
		if decision.Status.Operation != nil && decision.Status.Operation.StartedAt != nil {
			elapsed := snapshot.Now.Sub(decision.Status.Operation.StartedAt.Time)
			rolloutDurationSeconds.Observe(elapsed.Seconds())
		}
		operationResultsTotal.WithLabelValues(string(v1alpha1.ResultSucceeded)).Inc()
	case ActionFinishRecovery:
		if decision.Status.Operation != nil && decision.Status.Operation.Recovery != nil &&
			decision.Status.Operation.Recovery.StartedAt != nil {
			elapsed := snapshot.Now.Sub(decision.Status.Operation.Recovery.StartedAt.Time)
			recoveryDurationSeconds.Observe(elapsed.Seconds())
		}
		operationResultsTotal.WithLabelValues(string(v1alpha1.ResultRolledBack)).Inc()
	case ActionRecordFailure:
		if decision.Status.Operation != nil {
			if decision.Status.Operation.StartedAt != nil {
				elapsed := snapshot.Now.Sub(decision.Status.Operation.StartedAt.Time)
				rolloutDurationSeconds.Observe(elapsed.Seconds())
			}
			if decision.Status.Operation.Recovery != nil && decision.Status.Operation.Recovery.StartedAt != nil {
				elapsed := snapshot.Now.Sub(decision.Status.Operation.Recovery.StartedAt.Time)
				recoveryDurationSeconds.Observe(elapsed.Seconds())
			}
		}
		operationResultsTotal.WithLabelValues(string(v1alpha1.ResultFailed)).Inc()
	}
}

// observeStatusWrite 记录 status 写入结果。
func observeStatusWrite(err error) {
	result := "success"
	if err != nil {
		result = "error"
	}
	statusWritesTotal.WithLabelValues(result).Inc()
}
