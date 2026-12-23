/*
Copyright 2021 The Kubernetes Authors All rights reserved.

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

package problemdetector

import (
	"context"
	"errors"
	"testing"
	"time"

	"k8s.io/node-problem-detector/pkg/types"
	"k8s.io/node-problem-detector/pkg/util/tomb"
)

// fakeMonitor mimics the real monitors: Stop waits for the goroutine that a successful Start creates.
type fakeMonitor struct {
	startErr error
	tomb     *tomb.Tomb
}

func (m *fakeMonitor) Start() (<-chan *types.Status, error) {
	if m.startErr != nil {
		return nil, m.startErr
	}
	go func() {
		<-m.tomb.Stopping()
		m.tomb.Done()
	}()
	return nil, nil
}

func (m *fakeMonitor) Stop() {
	m.tomb.Stop()
}

func TestEmpty(t *testing.T) {
	pd := NewProblemDetector([]types.Monitor{}, []types.Exporter{})
	if err := pd.Run(context.Background()); err == nil {
		t.Error("expected error when running an empty problem detector")
	}
}

func TestRunNoMonitorStarted(t *testing.T) {
	failed := &fakeMonitor{startErr: errors.New("start failed"), tomb: tomb.NewTomb()}
	pd := NewProblemDetector([]types.Monitor{failed}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := pd.Run(ctx); err == nil {
		t.Error("expected error when no monitor started")
	}
}

func TestRunStopsOnlyStartedMonitors(t *testing.T) {
	failed := &fakeMonitor{startErr: errors.New("start failed"), tomb: tomb.NewTomb()}
	started := &fakeMonitor{tomb: tomb.NewTomb()}
	pd := NewProblemDetector([]types.Monitor{failed, started}, nil)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan error, 1)
	go func() { done <- pd.Run(ctx) }()

	select {
	case err := <-done:
		if err != nil {
			t.Errorf("unexpected error from Run: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after its context was cancelled")
	}
	select {
	case <-started.tomb.Stopping():
	default:
		t.Error("Run did not stop the monitor that started")
	}
}
