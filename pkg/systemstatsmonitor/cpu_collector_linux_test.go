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
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	ssmtypes "k8s.io/node-problem-detector/pkg/systemstatsmonitor/types"
)

func TestRecordUsageInSeconds(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	oldProvider := otel.GetMeterProvider()
	t.Cleanup(func() { otel.SetMeterProvider(oldProvider) })
	otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))

	// gopsutil reads /proc/stat from HOST_PROC.
	procPath := t.TempDir()
	t.Setenv("HOST_PROC", procPath)

	cfg := &ssmtypes.CPUStatsConfig{}
	if err := json.Unmarshal([]byte(fakeCPUConfig), cfg); err != nil {
		t.Fatalf("Failed to parse the CPU config: %v", err)
	}
	cc := NewCPUCollectorOrDie(cfg, procPath)

	// /proc/stat counts in 1/100 of a second.
	for _, step := range []struct {
		stat string
		want map[string]float64
	}{
		{
			stat: "cpu 1000 2000 3000 4000 5000 6000 7000 8000 9000 10000\n",
			want: map[string]float64{
				"user": 10, "nice": 20, "system": 30, "idle": 40, "iowait": 50,
				"irq": 60, "softirq": 70, "steal": 80, "guest": 90, "guest_nice": 100,
			},
		},
		{
			stat: "cpu 1100 2200 3300 4400 5500 6600 7700 8800 9900 11000\n",
			want: map[string]float64{
				"user": 11, "nice": 22, "system": 33, "idle": 44, "iowait": 55,
				"irq": 66, "softirq": 77, "steal": 88, "guest": 99, "guest_nice": 110,
			},
		},
	} {
		if err := os.WriteFile(filepath.Join(procPath, "stat"), []byte(step.stat), 0o600); err != nil {
			t.Fatalf("Failed to write stat: %v", err)
		}
		cc.recordUsage()

		if got := exportedUsageTime(t, reader); !maps.Equal(got, step.want) {
			t.Errorf("cpu_usage_time for %q: expected %v, got %v", step.stat, step.want, got)
		}
	}
}

// exportedUsageTime returns cpu_usage_time by state, as an exporter reads it.
func exportedUsageTime(t *testing.T, reader sdkmetric.Reader) map[string]float64 {
	t.Helper()
	var collected metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &collected); err != nil {
		t.Fatalf("Failed to collect metrics: %v", err)
	}
	usage := map[string]float64{}
	for _, scope := range collected.ScopeMetrics {
		for _, m := range scope.Metrics {
			data, ok := m.Data.(metricdata.Sum[float64])
			if m.Name != "cpu_usage_time" || !ok {
				continue
			}
			for _, point := range data.DataPoints {
				state, _ := point.Attributes.Value(attribute.Key(stateLabel))
				usage[state.AsString()] = point.Value
			}
		}
	}
	return usage
}
