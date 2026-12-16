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
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/metric/metricdata/metricdatatest"

	ssmtypes "k8s.io/node-problem-detector/pkg/systemstatsmonitor/types"
	"k8s.io/node-problem-detector/pkg/util/metrics"
)

func TestOSFeatureCollector(t *testing.T) {
	feature := func(name string, enabled int64, value string) metricdata.DataPoint[int64] {
		return metricdata.DataPoint[int64]{
			Attributes: attribute.NewSet(attribute.String("os_feature", name), attribute.String("value", value)),
			Value:      enabled,
		}
	}

	for _, tc := range []struct {
		name    string
		cmdline string
		modules string
		want    []metricdata.DataPoint[int64]
	}{
		{
			name:    "NVIDIA and known modules",
			cmdline: "csm.enabled=1 module.sig_enforce=1 loadpin.enabled=1",
			modules: "nvidia_uvm 4096 0 - Live 0x0 (POE)\n" +
				"known_driver 4096 0 - Live 0x0 (O)\n",
			want: []metricdata.DataPoint[int64]{
				feature("KTD", 1, ""),
				feature("UnifiedCgroupHierarchy", 0, ""),
				feature("KernelModuleIntegrity", 1, ""),
				feature("GPUSupport", 1, ""),
				feature("UnknownModules", 0, ""),
			},
		},
		{
			name:    "signature enforcement alone with unknown modules",
			cmdline: "systemd.unified_cgroup_hierarchy=1 module.sig_enforce=1",
			modules: "custom_driver 4096 0 - Live 0x0 (O)\n" +
				"ext4 4096 0 - Live 0x0\n" +
				"vendor_driver 4096 0 - Live 0x0 (P)\n",
			want: []metricdata.DataPoint[int64]{
				feature("KTD", 0, ""),
				feature("UnifiedCgroupHierarchy", 1, ""),
				feature("KernelModuleIntegrity", 0, ""),
				feature("GPUSupport", 0, ""),
				feature("UnknownModules", 1, "custom_driver,vendor_driver"),
			},
		},
		{
			name:    "load pinning alone with no modules",
			cmdline: "loadpin.enabled=1",
			want: []metricdata.DataPoint[int64]{
				feature("KTD", 0, ""),
				feature("UnifiedCgroupHierarchy", 0, ""),
				feature("KernelModuleIntegrity", 0, ""),
				feature("GPUSupport", 0, ""),
				feature("UnknownModules", 0, ""),
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proc := t.TempDir()
			knownModules := filepath.Join(proc, "known-modules.json")
			require.NoError(t, os.WriteFile(filepath.Join(proc, "cmdline"), []byte(tc.cmdline), 0o600))
			require.NoError(t, os.WriteFile(filepath.Join(proc, "modules"), []byte(tc.modules), 0o600))
			require.NoError(t, os.WriteFile(knownModules, []byte(`[{"moduleName":"known_driver"}]`), 0o600))

			reader := sdkmetric.NewManualReader()
			defer otel.SetMeterProvider(otel.GetMeterProvider())
			otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))

			collector := NewOsFeatureCollectorOrDie(&ssmtypes.OSFeatureStatsConfig{
				KnownModulesConfigPath: knownModules,
				MetricsConfigs: map[string]ssmtypes.MetricConfig{
					string(metrics.OSFeatureID): {DisplayName: "system/os_feature"},
				},
			}, proc)
			collector.collect()

			var rm metricdata.ResourceMetrics
			require.NoError(t, reader.Collect(t.Context(), &rm))
			require.Len(t, rm.ScopeMetrics, 1)
			require.Len(t, rm.ScopeMetrics[0].Metrics, 1)
			m := rm.ScopeMetrics[0].Metrics[0]
			require.Equal(t, "system_os_feature", m.Name)
			gauge, ok := m.Data.(metricdata.Gauge[int64])
			require.True(t, ok, "expected an int64 gauge, got %T", m.Data)
			metricdatatest.AssertEqual(t, metricdata.Gauge[int64]{DataPoints: tc.want}, gauge, metricdatatest.IgnoreTimestamp())
		})
	}
}

func TestOSFeatureCollectorDisabled(t *testing.T) {
	// With the metric disabled, the collector must not read any proc files.
	collector := NewOsFeatureCollectorOrDie(&ssmtypes.OSFeatureStatsConfig{}, t.TempDir())
	collector.collect()
}
