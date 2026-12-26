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

package v1alpha1

import (
	"testing"
	"time"
)

// TestRuntimeDefaults 验证 runtime 的空值折叠与快照往返。
func TestRuntimeDefaults(t *testing.T) {
	empty := RuntimeSpec{}
	if got := empty.ProtocolOrDefault(); got != ProtocolOpenAI {
		t.Fatalf("空协议应折叠成 %q，实际 %q", ProtocolOpenAI, got)
	}
	if got := empty.PathOrDefault(); got != InferencePathChatCompletions {
		t.Fatalf("空路径应折叠成 %q，实际 %q", InferencePathChatCompletions, got)
	}
	if got := (RuntimeSpec{Path: "/v1/invalid"}).PathOrDefault(); got != "/v1/invalid" {
		t.Fatalf("非空非法路径应原样保留供校验，实际 %q", got)
	}
	if got := empty.PortOrDefault(); got != DefaultRuntimePort {
		t.Fatalf("空端口应折叠成 %d，实际 %d", DefaultRuntimePort, got)
	}

	original := RuntimeSpec{
		Protocol:      ProtocolOpenAI,
		Model:         "demo",
		Path:          InferencePathCompletions,
		Port:          9000,
		AuthSecretRef: "demo-auth",
	}
	restored := original.Snapshot().AsSpec()
	if restored != original {
		t.Fatalf("快照往返应保持相等：%+v != %+v", restored, original)
	}
}

// TestTimeBudgetDurations 验证三种预算独立且 0 折叠成默认值。
func TestTimeBudgetDurations(t *testing.T) {
	empty := TimeBudget{}
	if empty.RolloutDuration() != time.Duration(DefaultRolloutSeconds)*time.Second {
		t.Fatal("发布预算应为默认值")
	}
	if empty.RecoveryDuration() != time.Duration(DefaultRecoverySeconds)*time.Second {
		t.Fatal("恢复预算应为默认值")
	}
	if empty.CleanupDuration() != time.Duration(DefaultCleanupSeconds)*time.Second {
		t.Fatal("收尾预算应为默认值")
	}

	if empty.PropagationDuration() != time.Duration(DefaultPropagationSeconds)*time.Second {
		t.Fatal("未指定传播等待应为默认值")
	}

	custom := TimeBudget{
		RolloutSeconds:     60,
		RecoverySeconds:    30,
		CleanupSeconds:     10,
		PropagationSeconds: new(int32(3)),
	}
	if custom.RolloutDuration() != time.Minute {
		t.Fatal("发布预算应为 60 秒")
	}
	if custom.PropagationDuration() != 3*time.Second {
		t.Fatal("传播等待应为 3 秒")
	}
	noWait := TimeBudget{PropagationSeconds: new(int32(0))}
	if noWait.PropagationDuration() != 0 {
		t.Fatalf("显式设为 0 时传播等待应为 0，实际 %v", noWait.PropagationDuration())
	}
}

// TestSpecDefaults 验证 spec 级默认值。
func TestSpecDefaults(t *testing.T) {
	spec := ModelCutoverSpec{}
	if spec.StrategyOrDefault() != UpdateStrategySurge {
		t.Fatal("默认更新方式应为 Surge")
	}
	if spec.ReplicasOrDefault() != DefaultReplicas {
		t.Fatal("默认副本数应为 1")
	}
	if spec.ServicePortOrDefault() != DefaultServicePort {
		t.Fatal("默认 Service 端口应为 8000")
	}
	if spec.GPU.ModeOrDefault() != GPUModeExclusive {
		t.Fatal("默认 GPU 模式应为独占整卡")
	}
}
