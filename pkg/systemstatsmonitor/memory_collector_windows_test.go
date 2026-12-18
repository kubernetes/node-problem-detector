/*
Copyright 2026 The Kubernetes Authors All rights reserved.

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

package systemstatsmonitor

import (
	"testing"

	"github.com/shirou/gopsutil/v4/mem"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	ssmtypes "k8s.io/node-problem-detector/pkg/systemstatsmonitor/types"
	"k8s.io/node-problem-detector/pkg/util/metrics"
)

// TestMemoryCollectorWindowsBytes verifies that memory/bytes_used is reported in
// bytes on Windows. gopsutil already returns bytes, so multiplying by 1024
// reported the memory 1024 times too large.
func TestMemoryCollectorWindowsBytes(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	previous := otel.GetMeterProvider()
	otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	defer otel.SetMeterProvider(previous)

	collector := NewMemoryCollectorOrDie(&ssmtypes.MemoryStatsConfig{
		MetricsConfigs: map[string]ssmtypes.MetricConfig{
			string(metrics.MemoryBytesUsedID): {DisplayName: "memory/bytes_used"},
		},
	})
	collector.collect()

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))

	var values map[string]int64
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "memory_bytes_used" {
				continue
			}
			gauge, ok := m.Data.(metricdata.Gauge[int64])
			require.True(t, ok, "expected an int64 gauge, got %T", m.Data)
			values = make(map[string]int64, len(gauge.DataPoints))
			for _, dp := range gauge.DataPoints {
				state, ok := dp.Attributes.Value(attribute.Key("state"))
				require.True(t, ok, "data point is missing the state label")
				values[state.AsString()] = dp.Value
			}
		}
	}
	require.NotNil(t, values, "memory_bytes_used metric was not recorded")
	require.Contains(t, values, "free")
	require.Contains(t, values, "used")

	vm, err := mem.VirtualMemory()
	require.NoError(t, err)
	total := int64(vm.Total)
	// The recorded free and used bytes add up to the machine's total memory.
	// Before the fix they added up to 1024 times that amount.
	assert.InDelta(t, float64(total), float64(values["free"]+values["used"]), float64(total)/100)
	assert.LessOrEqual(t, values["free"], total)
	assert.LessOrEqual(t, values["used"], total)
}
