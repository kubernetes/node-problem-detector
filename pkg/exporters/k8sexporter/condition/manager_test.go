/*
Copyright 2016 The Kubernetes Authors All rights reserved.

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

package condition

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	testclock "k8s.io/utils/clock/testing"

	"k8s.io/node-problem-detector/cmd/options"
	"k8s.io/node-problem-detector/pkg/exporters/k8sexporter/problemclient"
	"k8s.io/node-problem-detector/pkg/types"
	problemutil "k8s.io/node-problem-detector/pkg/util"
)

const heartbeatPeriod = 1 * time.Minute

func newTestManager() (*conditionManager, *problemclient.FakeProblemClient, *testclock.FakeClock) {
	fakeClient := problemclient.NewFakeProblemClient()
	fakeClock := testclock.NewFakeClock(time.Now())
	manager := NewConditionManager(fakeClient, fakeClock, heartbeatPeriod)
	return manager.(*conditionManager), fakeClient, fakeClock
}

func newTestCondition(condition string) types.Condition {
	return types.Condition{
		Type:       condition,
		Status:     types.True,
		Transition: time.Now(),
		Reason:     "TestReason",
		Message:    "test message",
	}
}

func TestNeedUpdates(t *testing.T) {
	m, _, _ := newTestManager()
	var c types.Condition
	for _, testCase := range []struct {
		name      string
		condition string
		update    bool
	}{
		{
			name:      "Init condition needs update",
			condition: "TestCondition",
			update:    true,
		},
		{
			name: "Same condition doesn't need update",
			// not set condition, the test will reuse the condition in last case.
			update: false,
		},
		{
			name:      "Same condition with different timestamp need update",
			condition: "TestCondition",
			update:    true,
		},
		{
			name:      "New condition needs update",
			condition: "TestConditionNew",
			update:    true,
		},
	} {
		tc := testCase
		t.Log(tc.name)
		if tc.condition != "" {
			// Guarantee that the time advances before creating a new condition.
			time.Sleep(time.Nanosecond)
			c = newTestCondition(tc.condition)
		}
		m.UpdateCondition(c)
		assert.Equal(t, tc.update, m.needUpdates(), tc.name)
		assert.Equal(t, c, m.conditions[c.Type], tc.name)
	}
}

func TestGetConditions(t *testing.T) {
	m, _, _ := newTestManager()
	assert.Empty(t, m.GetConditions())
	testCondition1 := newTestCondition("TestCondition1")
	testCondition2 := newTestCondition("TestCondition2")
	m.UpdateCondition(testCondition1)
	m.UpdateCondition(testCondition2)
	assert.True(t, m.needUpdates())
	assert.Contains(t, m.GetConditions(), testCondition1)
	assert.Contains(t, m.GetConditions(), testCondition2)
}

func TestResync(t *testing.T) {
	m, fakeClient, fakeClock := newTestManager()
	condition := newTestCondition("TestCondition")
	m.conditions = map[string]types.Condition{condition.Type: condition}
	m.sync(context.Background())
	expected := []v1.NodeCondition{problemutil.ConvertToAPICondition(condition)}
	assert.Nil(t, fakeClient.AssertConditions(expected), "Condition should be updated via client")

	assert.False(t, m.needResync(), "Should not resync before resync period")
	fakeClock.Step(resyncPeriod)
	assert.False(t, m.needResync(), "Should not resync after resync period without resync needed")

	fakeClient.InjectError("SetConditions", fmt.Errorf("injected error"))
	m.sync(context.Background())

	assert.False(t, m.needResync(), "Should not resync before resync period")
	fakeClock.Step(resyncPeriod)
	assert.True(t, m.needResync(), "Should resync after resync period and resync is needed")
}

func TestHeartbeat(t *testing.T) {
	m, fakeClient, fakeClock := newTestManager()
	condition := newTestCondition("TestCondition")
	m.conditions = map[string]types.Condition{condition.Type: condition}
	m.sync(context.Background())
	expected := []v1.NodeCondition{problemutil.ConvertToAPICondition(condition)}
	assert.Nil(t, fakeClient.AssertConditions(expected), "Condition should be updated via client")

	assert.False(t, m.needHeartbeat(), "Should not heartbeat before heartbeat period")

	fakeClock.Step(heartbeatPeriod)
	assert.True(t, m.needHeartbeat(), "Should heartbeat after heartbeat period")
}

type nodeLifecycleClient struct {
	*problemclient.FakeProblemClient
	exists     bool
	patchError error
	probeError error
	patches    int
	probes     int
}

func nodeNotFound() error {
	return apierrors.NewNotFound(schema.GroupResource{Resource: "nodes"}, "test-node")
}

func (c *nodeLifecycleClient) SetConditions(ctx context.Context, conditions []v1.NodeCondition) error {
	c.patches++
	if !c.exists {
		return nodeNotFound()
	}
	if c.patchError != nil {
		return c.patchError
	}
	return c.FakeProblemClient.SetConditions(ctx, conditions)
}

func (c *nodeLifecycleClient) GetNode(context.Context) (*v1.Node, error) {
	c.probes++
	if c.probeError != nil {
		return nil, c.probeError
	}
	if !c.exists {
		return nil, nodeNotFound()
	}
	return &v1.Node{}, nil
}

func TestNodeAbsencePausesUpdatesAndRecovers(t *testing.T) {
	m, fakeClient, fakeClock := newTestManager()
	client := &nodeLifecycleClient{FakeProblemClient: fakeClient}
	m.client = client
	m.heartbeatPeriod = time.Second
	condition := newTestCondition("TestCondition")
	m.UpdateCondition(condition)
	require.True(t, m.needUpdates())
	m.sync(context.Background())
	require.True(t, m.nodeAbsent)

	for second := 1; second <= 180; second++ {
		fakeClock.Step(time.Second)
		condition.Message = fmt.Sprintf("update %d", second)
		m.UpdateCondition(condition)
		require.True(t, m.needUpdates())
		require.True(t, m.needHeartbeat())
		m.sync(context.Background())
		require.Equal(t, 1, client.patches, "status writes must remain paused")
		require.Equal(t, second/60, client.probes, "existence checks must be bounded")
	}

	client.exists = true
	fakeClock.Step(59 * time.Second)
	m.sync(context.Background())
	require.Equal(t, 3, client.probes)
	require.Equal(t, 1, client.patches)

	fakeClock.Step(time.Second)
	m.sync(context.Background())
	assert.Equal(t, 4, client.probes)
	assert.Equal(t, 2, client.patches)
	assert.False(t, m.nodeAbsent)
	assert.False(t, m.resyncNeeded)
	assert.NoError(t, fakeClient.AssertConditions([]v1.NodeCondition{problemutil.ConvertToAPICondition(condition)}))
	assert.False(t, m.needHeartbeat())
	fakeClock.Step(time.Second)
	assert.True(t, m.needHeartbeat())
}

func TestNodeAbsenceProbeFailureRemainsBounded(t *testing.T) {
	for _, probeError := range []error{nodeNotFound(), fmt.Errorf("temporary API failure")} {
		t.Run(probeError.Error(), func(t *testing.T) {
			m, fakeClient, fakeClock := newTestManager()
			client := &nodeLifecycleClient{FakeProblemClient: fakeClient}
			m.client = client
			m.sync(context.Background())
			client.exists = true
			client.probeError = probeError

			for attempt := 1; attempt <= 2; attempt++ {
				fakeClock.Step(time.Minute)
				m.sync(context.Background())
				assert.Equal(t, attempt, client.probes)
				assert.Equal(t, 1, client.patches)
				assert.True(t, m.nodeAbsent)
				m.sync(context.Background())
				assert.Equal(t, attempt, client.probes)
			}

			client.probeError = nil
			fakeClock.Step(time.Minute)
			m.sync(context.Background())
			assert.False(t, m.nodeAbsent)
			assert.Equal(t, 2, client.patches)
		})
	}
}

func TestNodeDisappearsAfterRecoveryProbe(t *testing.T) {
	m, fakeClient, fakeClock := newTestManager()
	client := &nodeLifecycleClient{FakeProblemClient: fakeClient}
	m.client = client
	m.sync(context.Background())
	client.exists = true
	client.patchError = nodeNotFound()

	fakeClock.Step(time.Minute)
	m.sync(context.Background())
	assert.True(t, m.nodeAbsent)
	assert.Equal(t, 1, client.probes)
	assert.Equal(t, 2, client.patches)
	fakeClock.Step(resyncPeriod)
	m.sync(context.Background())
	assert.Equal(t, 1, client.probes)
	assert.Equal(t, 2, client.patches)
}

func TestTransientConditionErrorKeepsNormalResync(t *testing.T) {
	m, fakeClient, fakeClock := newTestManager()
	client := &nodeLifecycleClient{
		FakeProblemClient: fakeClient,
		exists:            true,
		patchError:        fmt.Errorf("temporary API failure"),
	}
	m.client = client
	m.sync(context.Background())
	require.False(t, m.nodeAbsent)
	require.False(t, m.needResync())
	fakeClock.Step(resyncPeriod)
	require.True(t, m.needResync())
	client.patchError = nil
	m.sync(context.Background())
	assert.Equal(t, 2, client.patches)
	assert.Zero(t, client.probes)
	assert.False(t, m.resyncNeeded)
}

func TestNodeDeletionAndReappearanceAgainstAPI(t *testing.T) {
	var exists atomic.Bool
	exists.Store(true)
	var patches, probes atomic.Int32
	received := make(chan []v1.NodeCondition, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPatch && r.URL.Path == "/api/v1/nodes/test-node/status":
			patches.Add(1)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/nodes/test-node":
			probes.Add(1)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		if !exists.Load() {
			w.WriteHeader(http.StatusNotFound)
			status := apierrors.NewNotFound(schema.GroupResource{Resource: "nodes"}, "test-node").ErrStatus
			if err := json.NewEncoder(w).Encode(status); err != nil {
				t.Errorf("encode NotFound response: %v", err)
			}
			return
		}
		node := v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "test-node"}}
		if r.Method == http.MethodPatch {
			if err := json.NewDecoder(r.Body).Decode(&node); err != nil {
				t.Errorf("decode condition patch: %v", err)
				http.Error(w, "invalid patch", http.StatusBadRequest)
				return
			}
			received <- node.Status.Conditions
		}
		if err := json.NewEncoder(w).Encode(node); err != nil {
			t.Errorf("encode Node response: %v", err)
		}
	}))
	defer server.Close()

	client := problemclient.NewClientOrDie(&options.NodeProblemDetectorOptions{
		NodeName:          "test-node",
		ApiServerOverride: server.URL + "?inClusterConfig=false",
		QPS:               100,
		Burst:             100,
	})
	fakeClock := testclock.NewFakeClock(time.Now())
	m := NewConditionManager(client, fakeClock, time.Second).(*conditionManager)
	condition := newTestCondition("TestCondition")
	m.UpdateCondition(condition)
	require.True(t, m.needUpdates())
	m.sync(context.Background())
	<-received

	exists.Store(false)
	m.sync(context.Background())
	require.True(t, m.nodeAbsent)
	require.EqualValues(t, 2, patches.Load(), "NotFound must not cause an immediate retry batch")
	for second := 1; second <= 60; second++ {
		fakeClock.Step(time.Second)
		condition.Message = fmt.Sprintf("absent update %d", second)
		m.UpdateCondition(condition)
		require.True(t, m.needUpdates())
		m.sync(context.Background())
	}
	require.EqualValues(t, 2, patches.Load())
	require.EqualValues(t, 1, probes.Load())

	exists.Store(true)
	fakeClock.Step(time.Minute)
	beforeRecovery := time.Now().Truncate(time.Second)
	m.sync(context.Background())
	conditions := <-received
	require.Len(t, conditions, 1)
	assert.Equal(t, condition.Message, conditions[0].Message)
	assert.False(t, conditions[0].LastHeartbeatTime.Time.Before(beforeRecovery))
	assert.EqualValues(t, 3, patches.Load())
	assert.EqualValues(t, 2, probes.Load())
	assert.False(t, m.nodeAbsent)
}
