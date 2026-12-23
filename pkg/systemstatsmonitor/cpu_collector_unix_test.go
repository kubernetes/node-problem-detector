//go:build unix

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
	"os"
	"path/filepath"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	ssmtypes "k8s.io/node-problem-detector/pkg/systemstatsmonitor/types"
)

func TestRecordSystemStatsRepeated(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	oldProvider := otel.GetMeterProvider()
	t.Cleanup(func() { otel.SetMeterProvider(oldProvider) })
	otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))

	cfg := &ssmtypes.CPUStatsConfig{}
	if err := json.Unmarshal([]byte(fakeCPUConfig), cfg); err != nil {
		t.Fatalf("Failed to parse the CPU config: %v", err)
	}
	cc := NewCPUCollectorOrDie(cfg, t.TempDir())

	// The order of the CPU fields in /proc/stat. The unit there is 1/100 of a second.
	stages := []string{"user", "nice", "system", "idle", "iowait", "iRQ", "softIRQ", "steal", "guest", "guestNice"}
	for _, step := range []struct {
		name           string
		stat           string
		wantCPU0       []float64
		wantCPU1User   float64
		wantInterrupts float64
		wantProcesses  float64
	}{
		{
			name:           "first collection",
			stat:           "cpu0 1000 2000 3000 4000 5000 6000 7000 8000 9000 10000\ncpu1 3000 0 0 0 0 0 0 0 0 0\nintr 9000\nprocesses 1000\n",
			wantCPU0:       []float64{10, 20, 30, 40, 50, 60, 70, 80, 90, 100},
			wantCPU1User:   30,
			wantInterrupts: 9000,
			wantProcesses:  1000,
		},
		{
			name:           "no change",
			stat:           "cpu0 1000 2000 3000 4000 5000 6000 7000 8000 9000 10000\ncpu1 3000 0 0 0 0 0 0 0 0 0\nintr 9000\nprocesses 1000\n",
			wantCPU0:       []float64{10, 20, 30, 40, 50, 60, 70, 80, 90, 100},
			wantCPU1User:   30,
			wantInterrupts: 9000,
			wantProcesses:  1000,
		},
		{
			name:           "cpu1 offline, iowait and interrupts go down",
			stat:           "cpu0 1100 2200 3300 4400 4900 6600 7700 8800 9900 11000\nintr 2000\nprocesses 1010\n",
			wantCPU0:       []float64{11, 22, 33, 44, 50, 66, 77, 88, 99, 110},
			wantCPU1User:   30,
			wantInterrupts: 9000,
			wantProcesses:  1010,
		},
		{
			name:           "cpu1 online again, iowait and interrupts go up",
			stat:           "cpu0 1100 2200 3300 4400 5100 6600 7700 8800 9900 11000\ncpu1 3100 0 0 0 0 0 0 0 0 0\nintr 2500\nprocesses 1010\n",
			wantCPU0:       []float64{11, 22, 33, 44, 52, 66, 77, 88, 99, 110},
			wantCPU1User:   31,
			wantInterrupts: 9500,
			wantProcesses:  1010,
		},
	} {
		if err := os.WriteFile(filepath.Join(cc.procPath, "stat"), []byte(step.stat), 0o600); err != nil {
			t.Fatalf("Failed to write stat: %v", err)
		}
		cc.recordSystemStats()

		want := map[string]float64{
			"cpu1 user":               step.wantCPU1User,
			"system_interrupts_total": step.wantInterrupts,
			"system_processes_total":  step.wantProcesses,
		}
		for i, stage := range stages {
			want["cpu0 "+stage] = step.wantCPU0[i]
		}
		got := exportedCounters(t, reader)
		for name := range want {
			if got[name] != want[name] {
				t.Errorf("%s: %s: expected %v, got %v", step.name, name, want[name], got[name])
			}
		}
	}
}

// exportedCounters returns the counters of the CPU collector as an exporter reads them.
func exportedCounters(t *testing.T, reader sdkmetric.Reader) map[string]float64 {
	t.Helper()
	var collected metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &collected); err != nil {
		t.Fatalf("Failed to collect metrics: %v", err)
	}
	counters := map[string]float64{}
	for _, scope := range collected.ScopeMetrics {
		for _, m := range scope.Metrics {
			switch data := m.Data.(type) {
			case metricdata.Sum[int64]:
				for _, point := range data.DataPoints {
					counters[m.Name] = float64(point.Value)
				}
			case metricdata.Sum[float64]:
				for _, point := range data.DataPoints {
					cpu, _ := point.Attributes.Value(attribute.Key(cpuLabel))
					stage, _ := point.Attributes.Value(attribute.Key(stageLabel))
					counters[cpu.AsString()+" "+stage.AsString()] = point.Value
				}
			}
		}
	}
	return counters
}
