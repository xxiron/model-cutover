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

package clock

import (
	"testing"
	"time"
)

// TestFakeClockAdvanceAndSet 验证假时钟的快进与定点设置。
func TestFakeClockAdvanceAndSet(t *testing.T) {
	start := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	fakeClock := NewFake(start)

	if got := fakeClock.Now(); !got.Equal(start) {
		t.Fatalf("初始时刻应为 %s，实际 %s", start, got)
	}

	fakeClock.Advance(5 * time.Minute)
	if got := fakeClock.Now(); !got.Equal(start.Add(5 * time.Minute)) {
		t.Fatalf("快进后应为 %s，实际 %s", start.Add(5*time.Minute), got)
	}

	next := start.Add(time.Hour)
	fakeClock.Set(next)
	if got := fakeClock.Now(); !got.Equal(next) {
		t.Fatalf("设置后应为 %s，实际 %s", next, got)
	}
}
