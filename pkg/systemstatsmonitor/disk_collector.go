/*
Copyright 2019 The Kubernetes Authors All rights reserved.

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
	"context"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/shirou/gopsutil/v4/disk"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"k8s.io/klog/v2"

	ssmtypes "k8s.io/node-problem-detector/pkg/systemstatsmonitor/types"
	"k8s.io/node-problem-detector/pkg/util/metrics"
	otelutil "k8s.io/node-problem-detector/pkg/util/otel"
)

type diskIOStats struct {
	last             disk.IOCountersStat
	ioTime           uint64
	weightedIO       uint64
	readCount        uint64
	writeCount       uint64
	mergedReadCount  uint64
	mergedWriteCount uint64
	readBytes        uint64
	writeBytes       uint64
	readTime         uint64
	writeTime        uint64
	avgQueueLen      float64
	hasHistory       bool
}

type diskUsageStats struct {
	fsType       string
	mountOptions string
	free         int64
	used         int64
	usedPercent  float64
}

type diskCollector struct {
	mIOTime         metric.Int64ObservableCounter
	mWeightedIO     metric.Int64ObservableCounter
	mAvgQueueLen    metric.Float64ObservableGauge
	mOpsCount       metric.Int64ObservableCounter
	mMergedOpsCount metric.Int64ObservableCounter
	mOpsBytes       metric.Int64ObservableCounter
	mOpsTime        metric.Int64ObservableCounter
	mBytesUsed      metric.Int64ObservableGauge
	mPercentUsed    metric.Float64ObservableGauge

	config *ssmtypes.DiskStatsConfig

	mu             sync.RWMutex
	ioMetrics      map[string]diskIOStats
	usageMetrics   map[string]diskUsageStats
	lastSampleTime time.Time
	registration   metric.Registration
}

func NewDiskCollectorOrDie(diskConfig *ssmtypes.DiskStatsConfig) *diskCollector {
	meter := otelutil.GetGlobalMeter()
	dc := &diskCollector{
		config:       diskConfig,
		ioMetrics:    make(map[string]diskIOStats),
		usageMetrics: make(map[string]diskUsageStats),
	}

	dc.mIOTime = newDiskInt64ObservableCounter(meter, metrics.DiskIOTimeID,
		diskConfig.MetricsConfigs[string(metrics.DiskIOTimeID)].DisplayName,
		"The IO time spent on the disk, in ms", "ms")
	dc.mWeightedIO = newDiskInt64ObservableCounter(meter, metrics.DiskWeightedIOID,
		diskConfig.MetricsConfigs[string(metrics.DiskWeightedIOID)].DisplayName,
		"The weighted IO on the disk, in ms", "ms")
	dc.mAvgQueueLen = newDiskFloat64ObservableGauge(meter, metrics.DiskAvgQueueLenID,
		diskConfig.MetricsConfigs[string(metrics.DiskAvgQueueLenID)].DisplayName,
		"The average queue length on the disk", "1")
	dc.mOpsCount = newDiskInt64ObservableCounter(meter, metrics.DiskOpsCountID,
		diskConfig.MetricsConfigs[string(metrics.DiskOpsCountID)].DisplayName,
		"Disk operations count", "1")
	dc.mMergedOpsCount = newDiskInt64ObservableCounter(meter, metrics.DiskMergedOpsCountID,
		diskConfig.MetricsConfigs[string(metrics.DiskMergedOpsCountID)].DisplayName,
		"Disk merged operations count", "1")
	dc.mOpsBytes = newDiskInt64ObservableCounter(meter, metrics.DiskOpsBytesID,
		diskConfig.MetricsConfigs[string(metrics.DiskOpsBytesID)].DisplayName,
		"Bytes transferred in disk operations", "1")
	dc.mOpsTime = newDiskInt64ObservableCounter(meter, metrics.DiskOpsTimeID,
		diskConfig.MetricsConfigs[string(metrics.DiskOpsTimeID)].DisplayName,
		"Time spent in disk operations, in ms", "ms")
	dc.mBytesUsed = newDiskInt64ObservableGauge(meter, metrics.DiskBytesUsedID,
		diskConfig.MetricsConfigs[string(metrics.DiskBytesUsedID)].DisplayName,
		"Disk bytes used, in Bytes", "Byte")
	dc.mPercentUsed = newDiskFloat64ObservableGauge(meter, metrics.DiskPercentUsedID,
		diskConfig.MetricsConfigs[string(metrics.DiskPercentUsedID)].DisplayName,
		"Disk usage in percentage of total space", "%")

	instruments := []metric.Observable{}
	if dc.mIOTime != nil {
		instruments = append(instruments, dc.mIOTime)
	}
	if dc.mWeightedIO != nil {
		instruments = append(instruments, dc.mWeightedIO)
	}
	if dc.mAvgQueueLen != nil {
		instruments = append(instruments, dc.mAvgQueueLen)
	}
	if dc.mOpsCount != nil {
		instruments = append(instruments, dc.mOpsCount)
	}
	if dc.mMergedOpsCount != nil {
		instruments = append(instruments, dc.mMergedOpsCount)
	}
	if dc.mOpsBytes != nil {
		instruments = append(instruments, dc.mOpsBytes)
	}
	if dc.mOpsTime != nil {
		instruments = append(instruments, dc.mOpsTime)
	}
	if dc.mBytesUsed != nil {
		instruments = append(instruments, dc.mBytesUsed)
	}
	if dc.mPercentUsed != nil {
		instruments = append(instruments, dc.mPercentUsed)
	}
	if len(instruments) > 0 {
		var err error
		dc.registration, err = meter.RegisterCallback(dc.observeMetrics, instruments...)
		if err != nil {
			klog.Fatalf("Error registering disk metric callback: %v", err)
		}
	}

	return dc
}

func diskMetricName(metricID metrics.MetricID, displayName string) string {
	if displayName == "" {
		return ""
	}
	name := metrics.NormalizeMetricName(displayName)
	if err := metrics.MetricMap.AddNormalizedMapping(metricID, name, displayName); err != nil {
		klog.Fatalf("Error registering metric name %q: %v", displayName, err)
		return ""
	}
	return name
}

func newDiskInt64ObservableCounter(meter metric.Meter, metricID metrics.MetricID, displayName, description, unit string) metric.Int64ObservableCounter {
	name := diskMetricName(metricID, displayName)
	if name == "" {
		return nil
	}
	instrument, err := meter.Int64ObservableCounter(name, metric.WithDescription(description), metric.WithUnit(unit))
	if err != nil {
		klog.Fatalf("Error initializing metric for %q: %v", metricID, err)
		return nil
	}
	return instrument
}

func newDiskInt64ObservableGauge(meter metric.Meter, metricID metrics.MetricID, displayName, description, unit string) metric.Int64ObservableGauge {
	name := diskMetricName(metricID, displayName)
	if name == "" {
		return nil
	}
	instrument, err := meter.Int64ObservableGauge(name, metric.WithDescription(description), metric.WithUnit(unit))
	if err != nil {
		klog.Fatalf("Error initializing metric for %q: %v", metricID, err)
		return nil
	}
	return instrument
}

func newDiskFloat64ObservableGauge(meter metric.Meter, metricID metrics.MetricID, displayName, description, unit string) metric.Float64ObservableGauge {
	name := diskMetricName(metricID, displayName)
	if name == "" {
		return nil
	}
	instrument, err := meter.Float64ObservableGauge(name, metric.WithDescription(description), metric.WithUnit(unit))
	if err != nil {
		klog.Fatalf("Error initializing metric for %q: %v", metricID, err)
		return nil
	}
	return instrument
}

func counterDelta(current, previous uint64) uint64 {
	if current >= previous {
		return current - previous
	}
	return current
}

func (dc *diskCollector) recordIOCounters(ioCountersStats map[string]disk.IOCountersStat, sampleTime time.Time) {
	if dc.mIOTime == nil && dc.mWeightedIO == nil && dc.mAvgQueueLen == nil &&
		dc.mOpsCount == nil && dc.mMergedOpsCount == nil && dc.mOpsBytes == nil && dc.mOpsTime == nil {
		return
	}

	dc.mu.Lock()
	defer dc.mu.Unlock()

	elapsedMs := sampleTime.Sub(dc.lastSampleTime).Seconds() * 1000
	next := make(map[string]diskIOStats, len(ioCountersStats))
	for deviceName, current := range ioCountersStats {
		stats := diskIOStats{last: current}
		previous, exists := dc.ioMetrics[deviceName]
		if !exists {
			stats.ioTime = current.IoTime
			stats.weightedIO = current.WeightedIO
			stats.readCount = current.ReadCount
			stats.writeCount = current.WriteCount
			stats.mergedReadCount = current.MergedReadCount
			stats.mergedWriteCount = current.MergedWriteCount
			stats.readBytes = current.ReadBytes
			stats.writeBytes = current.WriteBytes
			stats.readTime = current.ReadTime
			stats.writeTime = current.WriteTime
		} else {
			stats.ioTime = previous.ioTime + counterDelta(current.IoTime, previous.last.IoTime)
			stats.weightedIO = previous.weightedIO + counterDelta(current.WeightedIO, previous.last.WeightedIO)
			stats.readCount = previous.readCount + counterDelta(current.ReadCount, previous.last.ReadCount)
			stats.writeCount = previous.writeCount + counterDelta(current.WriteCount, previous.last.WriteCount)
			stats.mergedReadCount = previous.mergedReadCount + counterDelta(current.MergedReadCount, previous.last.MergedReadCount)
			stats.mergedWriteCount = previous.mergedWriteCount + counterDelta(current.MergedWriteCount, previous.last.MergedWriteCount)
			stats.readBytes = previous.readBytes + counterDelta(current.ReadBytes, previous.last.ReadBytes)
			stats.writeBytes = previous.writeBytes + counterDelta(current.WriteBytes, previous.last.WriteBytes)
			stats.readTime = previous.readTime + counterDelta(current.ReadTime, previous.last.ReadTime)
			stats.writeTime = previous.writeTime + counterDelta(current.WriteTime, previous.last.WriteTime)
			if elapsedMs > 0 {
				stats.avgQueueLen = float64(counterDelta(current.WeightedIO, previous.last.WeightedIO)) / elapsedMs
			}
			stats.hasHistory = true
		}
		next[deviceName] = stats
	}

	// Replacing this snapshot drops both per-device counter history and metric
	// series for devices that disappeared since the last successful scrape.
	dc.ioMetrics = next
	dc.lastSampleTime = sampleTime
}

func (dc *diskCollector) observeMetrics(_ context.Context, observer metric.Observer) error {
	dc.mu.RLock()
	defer dc.mu.RUnlock()

	for deviceName, stats := range dc.ioMetrics {
		deviceAttrs := metric.WithAttributes(attribute.String(deviceNameLabel, deviceName))
		if dc.mIOTime != nil {
			observer.ObserveInt64(dc.mIOTime, int64(stats.ioTime), deviceAttrs)
		}
		if dc.mWeightedIO != nil {
			observer.ObserveInt64(dc.mWeightedIO, int64(stats.weightedIO), deviceAttrs)
		}
		if dc.mAvgQueueLen != nil && stats.hasHistory {
			observer.ObserveFloat64(dc.mAvgQueueLen, stats.avgQueueLen, deviceAttrs)
		}

		if dc.mOpsCount != nil {
			observer.ObserveInt64(dc.mOpsCount, int64(stats.readCount), metric.WithAttributes(
				attribute.String(deviceNameLabel, deviceName), attribute.String(directionLabel, "read")))
			observer.ObserveInt64(dc.mOpsCount, int64(stats.writeCount), metric.WithAttributes(
				attribute.String(deviceNameLabel, deviceName), attribute.String(directionLabel, "write")))
		}
		if dc.mMergedOpsCount != nil {
			observer.ObserveInt64(dc.mMergedOpsCount, int64(stats.mergedReadCount), metric.WithAttributes(
				attribute.String(deviceNameLabel, deviceName), attribute.String(directionLabel, "read")))
			observer.ObserveInt64(dc.mMergedOpsCount, int64(stats.mergedWriteCount), metric.WithAttributes(
				attribute.String(deviceNameLabel, deviceName), attribute.String(directionLabel, "write")))
		}
		if dc.mOpsBytes != nil {
			observer.ObserveInt64(dc.mOpsBytes, int64(stats.readBytes), metric.WithAttributes(
				attribute.String(deviceNameLabel, deviceName), attribute.String(directionLabel, "read")))
			observer.ObserveInt64(dc.mOpsBytes, int64(stats.writeBytes), metric.WithAttributes(
				attribute.String(deviceNameLabel, deviceName), attribute.String(directionLabel, "write")))
		}
		if dc.mOpsTime != nil {
			observer.ObserveInt64(dc.mOpsTime, int64(stats.readTime), metric.WithAttributes(
				attribute.String(deviceNameLabel, deviceName), attribute.String(directionLabel, "read")))
			observer.ObserveInt64(dc.mOpsTime, int64(stats.writeTime), metric.WithAttributes(
				attribute.String(deviceNameLabel, deviceName), attribute.String(directionLabel, "write")))
		}
	}

	for deviceName, stats := range dc.usageMetrics {
		if dc.mBytesUsed != nil {
			observer.ObserveInt64(dc.mBytesUsed, stats.free, metric.WithAttributes(
				attribute.String(deviceNameLabel, deviceName),
				attribute.String(fsTypeLabel, stats.fsType),
				attribute.String(mountOptionLabel, stats.mountOptions),
				attribute.String(stateLabel, "free")))
			observer.ObserveInt64(dc.mBytesUsed, stats.used, metric.WithAttributes(
				attribute.String(deviceNameLabel, deviceName),
				attribute.String(fsTypeLabel, stats.fsType),
				attribute.String(mountOptionLabel, stats.mountOptions),
				attribute.String(stateLabel, "used")))
		}
		if dc.mPercentUsed != nil {
			observer.ObserveFloat64(dc.mPercentUsed, stats.usedPercent, metric.WithAttributes(
				attribute.String(deviceNameLabel, deviceName)))
		}
	}

	return nil
}

func (dc *diskCollector) collect() {
	if dc == nil {
		return
	}

	// List available devices.
	devices := []string{}
	if dc.config.IncludeRootBlk {
		devices = append(devices, listRootBlockDevices(dc.config.LsblkTimeout)...)
	}

	partitions, err := disk.Partitions(false)
	if err != nil {
		klog.Errorf("Failed to list disk partitions: %v", err)
		return
	}

	if dc.config.IncludeAllAttachedBlk {
		devices = append(devices, listAttachedBlockDevices(partitions)...)
	}

	// Fetch metrics from /proc, /sys.
	ioCountersStats, err := disk.IOCounters(devices...)
	if err != nil {
		klog.Errorf("Failed to retrieve disk IO counters: %v", err)
		return
	}
	sampleTime := time.Now()

	// Record metrics regarding disk IO.
	dc.recordIOCounters(ioCountersStats, sampleTime)

	// Record metrics regarding disk space usage.
	dc.recordDiskUsage(partitions)
}

func (dc *diskCollector) recordDiskUsage(partitions []disk.PartitionStat) {
	if dc.mBytesUsed == nil && dc.mPercentUsed == nil {
		return
	}

	dc.mu.RLock()
	previous := make(map[string]diskUsageStats, len(dc.usageMetrics))
	for deviceName, stats := range dc.usageMetrics {
		previous[deviceName] = stats
	}
	dc.mu.RUnlock()

	// Keep one row per device even when it has multiple mount points.
	seen := make(map[string]bool)
	next := make(map[string]diskUsageStats, len(partitions))
	for _, partition := range partitions {
		if seen[partition.Device] {
			continue
		}
		seen[partition.Device] = true

		deviceName := strings.TrimPrefix(partition.Device, "/dev/")
		usageStat, err := disk.Usage(partition.Mountpoint)
		if err != nil {
			klog.Errorf("Failed to retrieve disk usage for %q: %v", partition.Mountpoint, err)
			if previousStats, ok := previous[deviceName]; ok {
				next[deviceName] = previousStats
			}
			continue
		}

		next[deviceName] = diskUsageStats{
			fsType:       partition.Fstype,
			mountOptions: strings.Join(partition.Opts, ","),
			free:         int64(usageStat.Free),
			used:         int64(usageStat.Used),
			usedPercent:  usageStat.UsedPercent,
		}
	}

	dc.mu.Lock()
	dc.usageMetrics = next
	dc.mu.Unlock()
}

// listRootBlockDevices lists all block devices that's not a slave or holder.
func listRootBlockDevices(timeout time.Duration) []string {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	// "-d" prevents printing slave or holder devices. i.e. /dev/sda1, /dev/sda2...
	// "-n" prevents printing the headings.
	// "-p NAME" specifies to only print the device name.
	cmd := exec.CommandContext(ctx, "lsblk", "-d", "-n", "-o", "NAME")
	stdout, err := cmd.Output()
	if err != nil {
		klog.Errorf("Error calling lsblk")
	}
	return strings.Split(strings.TrimSpace(string(stdout)), "\n")
}

// listAttachedBlockDevices lists all currently attached block devices.
func listAttachedBlockDevices(partitions []disk.PartitionStat) []string {
	blks := []string{}

	for _, partition := range partitions {
		blks = append(blks, partition.Device)
	}
	return blks
}
