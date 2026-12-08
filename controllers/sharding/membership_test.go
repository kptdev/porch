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
	if err := appsv1.AddToScheme(s); err != nil {
		t.Fatalf("add appsv1 to scheme: %v", err)
	}
	return s
}

func statefulSet(replicas *int32) *appsv1.StatefulSet {
	return &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: testSTS, Namespace: testNS},
		Spec:       appsv1.StatefulSetSpec{Replicas: replicas},
	}
}

//go:fix inline
func int32p(v int32) *int32 { return new(v) }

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
	got := handleUpdate(s, int32p(2), int32p(3), func(_ context.Context, oldN, newN int) []reconcile.Request {
		seen = [3]int{oldN, newN, s.NumShards()}
		return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: "ns", Name: "repo"}}}
	})
	if seen != [3]int{2, 3, 3} {
		t.Fatalf("moved saw old/new/current %v, want [2 3 3]", seen)
	}
	if len(got) != 1 || got[0].Name != "repo" {
		t.Fatalf("enqueued %v", got)
	}
}

func TestCountChangeHandler_UnchangedReplicasIsNoOp(t *testing.T) {
	s := NewSharding(0, 3)
	got := handleUpdate(s, int32p(3), int32p(3), func(context.Context, int, int) []reconcile.Request {
		t.Fatal("moved must not run when replicas did not change")
		return nil
	})
	if len(got) != 0 || s.NumShards() != 3 {
		t.Fatalf("got %v, count %d", got, s.NumShards())
	}
}

func TestCountChangeHandler_NilReplicasMeansOne(t *testing.T) {
	s := NewSharding(0, 2)
	handleUpdate(s, int32p(2), nil, func(context.Context, int, int) []reconcile.Request { return nil })
	if s.NumShards() != 1 || !s.Disabled() {
		t.Fatalf("NumShards = %d, want 1 (disabled)", s.NumShards())
	}
}

// Create (sent at startup for the existing StatefulSet) and delete leave the count to Prime.
func TestCountChangeHandler_IgnoresCreateAndDelete(t *testing.T) {
	s := NewSharding(0, 2)
	q := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
	defer q.ShutDown()
	h := s.CountChangeHandler(func(context.Context, int, int) []reconcile.Request {
		t.Fatal("moved must not run")
		return nil
	})
	h.Create(context.Background(), event.CreateEvent{Object: statefulSet(int32p(5))}, q)
	h.Delete(context.Background(), event.DeleteEvent{Object: statefulSet(int32p(5))}, q)
	if s.NumShards() != 2 || q.Len() != 0 {
		t.Fatalf("count %d, queued %d", s.NumShards(), q.Len())
	}
}

func TestStatefulSetPredicate_OnlyTheControllersStatefulSet(t *testing.T) {
	p := StatefulSetPredicate(types.NamespacedName{Namespace: testNS, Name: testSTS})
	own := statefulSet(int32p(2))
	other := statefulSet(int32p(2))
	other.Name = "something-else"
	if !p.Update(event.UpdateEvent{ObjectOld: own, ObjectNew: own}) {
		t.Fatal("own StatefulSet must pass")
	}
	if p.Update(event.UpdateEvent{ObjectOld: other, ObjectNew: other}) {
		t.Fatal("other StatefulSets must be filtered out")
	}
}

func TestMembership_Prime_SetsInitialCount(t *testing.T) {
	sharding := NewSharding(0, 1)
	c := fake.NewClientBuilder().WithScheme(membershipScheme(t)).
		WithObjects(statefulSet(int32p(4))).Build()

	m := NewMembershipProvider(c, testNS, testSTS, sharding)
	if err := m.Prime(context.Background(), c); err != nil {
		t.Fatalf("Prime() error = %v", err)
	}
	if sharding.NumShards() != 4 {
		t.Errorf("after Prime: NumShards = %d, want 4", sharding.NumShards())
	}
}

func TestMembership_Prime_NoStatefulSetKeepsFlagCount(t *testing.T) {
	// Running as a plain Deployment (no StatefulSet) must leave the seeded count
	// untouched — sharding stays off.
	sharding := NewSharding(0, 1)
	c := fake.NewClientBuilder().WithScheme(membershipScheme(t)).Build()

	m := NewMembershipProvider(c, testNS, testSTS, sharding)
	if err := m.Prime(context.Background(), c); err != nil {
		t.Fatalf("Prime() error = %v (want nil when STS absent)", err)
	}
	if sharding.NumShards() != 1 {
		t.Errorf("after Prime with no STS: NumShards = %d, want 1 (unchanged)", sharding.NumShards())
	}
}

func TestMembership_Prime_PropagatesNonNotFoundError(t *testing.T) {
	sharding := NewSharding(0, 1)
	// A reader that fails with a non-NotFound error must surface from Prime.
	m := NewMembershipProvider(nil, testNS, testSTS, sharding)
	err := m.Prime(context.Background(), errReader{err: errBoom})
	if err == nil {
		t.Fatal("Prime() = nil, want error on non-NotFound read failure")
	}
	if sharding.NumShards() != 1 {
		t.Errorf("NumShards = %d, want 1 (unchanged on error)", sharding.NumShards())
	}
}

func TestPodNameFromEnv(t *testing.T) {
	// POD_NAME wins over HOSTNAME.
	t.Setenv("POD_NAME", "porch-controllers-2")
	t.Setenv("HOSTNAME", "some-host")
	if got := PodNameFromEnv(); got != "porch-controllers-2" {
		t.Errorf("PodNameFromEnv() = %q, want porch-controllers-2", got)
	}

	// Falls back to HOSTNAME when POD_NAME is unset.
	os.Unsetenv("POD_NAME")
	if got := PodNameFromEnv(); got != "some-host" {
		t.Errorf("PodNameFromEnv() = %q, want some-host", got)
	}

	// Falls back to os.Hostname() when both env vars are empty.
	os.Unsetenv("HOSTNAME")
	hn, _ := os.Hostname()
	if got := PodNameFromEnv(); got != hn {
		t.Errorf("PodNameFromEnv() = %q, want os.Hostname() %q", got, hn)
	}
}
