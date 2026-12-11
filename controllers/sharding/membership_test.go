// Copyright 2026 The kpt Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package sharding

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

var errBoom = errors.New("boom")

// errReader is a client.Reader whose Get always fails with a (non-NotFound)
// error, used to exercise error propagation in Prime.
type errReader struct {
	client.Reader
	err error
}

func (r errReader) Get(context.Context, client.ObjectKey, client.Object, ...client.GetOption) error {
	return r.err
}

const (
	testNS  = "porch-system"
	testSTS = "porch-controllers"
)

func membershipScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	require.NoError(t, appsv1.AddToScheme(s))
	return s
}

func statefulSet(replicas *int32) *appsv1.StatefulSet {
	return &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: testSTS, Namespace: testNS},
		Spec:       appsv1.StatefulSetSpec{Replicas: replicas},
	}
}

// handleUpdate runs CountChangeHandler for an update of the StatefulSet and returns what it enqueued.
func handleUpdate(s *Sharding, oldReplicas, newReplicas *int32, moved MovedFunc) []reconcile.Request {
	q := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
	defer q.ShutDown()
	s.CountChangeHandler(moved).Update(context.Background(),
		event.UpdateEvent{ObjectOld: statefulSet(oldReplicas), ObjectNew: statefulSet(newReplicas)}, q)
	var got []reconcile.Request
	for q.Len() > 0 {
		req, _ := q.Get()
		got = append(got, req)
		q.Done(req)
	}
	return got
}

// The count is set before moved runs, so the re-queued reconciles see the new owner.
func TestCountChangeHandler_SetsCountThenEnqueuesMoved(t *testing.T) {
	s := NewSharding(0, 2)
	var seen [3]int
	got := handleUpdate(s, new(int32(2)), new(int32(3)), func(_ context.Context, oldN, newN int) []reconcile.Request {
		seen = [3]int{oldN, newN, s.NumShards()}
		return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: "ns", Name: "repo"}}}
	})
	assert.Equal(t, [3]int{2, 3, 3}, seen, "moved saw old/new/current")
	require.Len(t, got, 1)
	assert.Equal(t, "repo", got[0].Name)
}

func TestCountChangeHandler_UnchangedReplicasIsNoOp(t *testing.T) {
	s := NewSharding(0, 3)
	got := handleUpdate(s, new(int32(3)), new(int32(3)), func(context.Context, int, int) []reconcile.Request {
		assert.Fail(t, "moved must not run when replicas did not change")
		return nil
	})
	assert.Empty(t, got)
	assert.Equal(t, 3, s.NumShards())
}

func TestCountChangeHandler_NilReplicasMeansOne(t *testing.T) {
	s := NewSharding(0, 2)
	handleUpdate(s, new(int32(2)), nil, func(context.Context, int, int) []reconcile.Request { return nil })
	assert.Equal(t, 1, s.NumShards())
	assert.True(t, s.Disabled())
}

// Create (sent at startup for the existing StatefulSet) and delete leave the count to Prime.
func TestCountChangeHandler_IgnoresCreateAndDelete(t *testing.T) {
	s := NewSharding(0, 2)
	q := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
	defer q.ShutDown()
	h := s.CountChangeHandler(func(context.Context, int, int) []reconcile.Request {
		assert.Fail(t, "moved must not run")
		return nil
	})
	h.Create(context.Background(), event.CreateEvent{Object: statefulSet(new(int32(5)))}, q)
	h.Delete(context.Background(), event.DeleteEvent{Object: statefulSet(new(int32(5)))}, q)
	assert.Equal(t, 2, s.NumShards())
	assert.Zero(t, q.Len())
}

func TestStatefulSetPredicate_OnlyTheControllersStatefulSet(t *testing.T) {
	p := StatefulSetPredicate(types.NamespacedName{Namespace: testNS, Name: testSTS})
	own := statefulSet(new(int32(2)))
	other := statefulSet(new(int32(2)))
	other.Name = "something-else"
	assert.True(t, p.Update(event.UpdateEvent{ObjectOld: own, ObjectNew: own}), "own StatefulSet must pass")
	assert.False(t, p.Update(event.UpdateEvent{ObjectOld: other, ObjectNew: other}), "other StatefulSets must be filtered out")
}

func TestMembership_Prime_SetsInitialCount(t *testing.T) {
	sharding := NewSharding(0, 1)
	c := fake.NewClientBuilder().WithScheme(membershipScheme(t)).
		WithObjects(statefulSet(new(int32(4)))).Build()

	m := NewMembershipProvider(c, testNS, testSTS, sharding)
	require.NoError(t, m.Prime(context.Background(), c))
	assert.Equal(t, 4, sharding.NumShards())
}

func TestMembership_Prime_NoStatefulSetKeepsFlagCount(t *testing.T) {
	// Running as a plain Deployment (no StatefulSet) must leave the seeded count
	// untouched — sharding stays off.
	sharding := NewSharding(0, 1)
	c := fake.NewClientBuilder().WithScheme(membershipScheme(t)).Build()

	m := NewMembershipProvider(c, testNS, testSTS, sharding)
	require.NoError(t, m.Prime(context.Background(), c), "want nil when STS absent")
	assert.Equal(t, 1, sharding.NumShards(), "unchanged")
}

func TestMembership_Prime_PropagatesNonNotFoundError(t *testing.T) {
	sharding := NewSharding(0, 1)
	// A reader that fails with a non-NotFound error must surface from Prime.
	m := NewMembershipProvider(nil, testNS, testSTS, sharding)
	err := m.Prime(context.Background(), errReader{err: errBoom})
	require.ErrorIs(t, err, errBoom)
	assert.Equal(t, 1, sharding.NumShards(), "unchanged on error")
}

func TestPodNameFromEnv(t *testing.T) {
	// POD_NAME wins over HOSTNAME.
	t.Setenv("POD_NAME", "porch-controllers-2")
	t.Setenv("HOSTNAME", "some-host")
	assert.Equal(t, "porch-controllers-2", PodNameFromEnv())

	// Falls back to HOSTNAME when POD_NAME is unset.
	os.Unsetenv("POD_NAME")
	assert.Equal(t, "some-host", PodNameFromEnv())

	// Falls back to os.Hostname() when both env vars are empty.
	os.Unsetenv("HOSTNAME")
	hn, _ := os.Hostname()
	assert.Equal(t, hn, PodNameFromEnv())
}
