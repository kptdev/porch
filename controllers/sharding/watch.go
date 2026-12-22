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

	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// MovedFunc returns the objects to reconcile after the shard count changed from oldN to newN.
type MovedFunc func(ctx context.Context, oldN, newN int) []reconcile.Request

// CountChangeHandler handles updates of the controllers' StatefulSet. On a spec.replicas change it sets the
// shard count, then enqueues what moved returns. The count is set first so the re-queued reconciles see the
// new owner; old and new counts come from the event, so the handlers of several controllers stay independent.
// Create and delete events are ignored: the count at startup comes from MembershipProvider.Prime.
func (s *Sharding) CountChangeHandler(moved MovedFunc) handler.EventHandler {
	return handler.Funcs{
		UpdateFunc: func(ctx context.Context, e event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			oldN, newN := replicas(e.ObjectOld), replicas(e.ObjectNew)
			if oldN == newN {
				return
			}
			s.SetNumShards(newN)
			for _, req := range moved(ctx, int(oldN), int(newN)) {
				q.Add(req)
			}
		},
	}
}

// StatefulSetPredicate passes events for the controllers' own StatefulSet only.
func StatefulSetPredicate(key types.NamespacedName) predicate.Predicate {
	return predicate.NewPredicateFuncs(func(o client.Object) bool {
		return o.GetNamespace() == key.Namespace && o.GetName() == key.Name
	})
}

// replicas returns spec.replicas of a StatefulSet; unset counts as 1, as in Prime.
func replicas(o client.Object) int32 {
	sts, ok := o.(*appsv1.StatefulSet)
	if !ok || sts.Spec.Replicas == nil {
		return 1
	}
	return *sts.Spec.Replicas
}
