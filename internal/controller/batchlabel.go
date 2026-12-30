/*
Copyright 2025.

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

package controller

import (
	"context"
	"encoding/json"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kruiserolloutv1beta1 "github.com/openkruise/kruise-rollout-api/rollouts/v1beta1"
)

// canaryFinished is whether a Kruise Rollout's canary is over: Kruise reports the rollout
// Healthy, or it is Disabled. A last step that is Completed is not the end (the workload
// may still be rolling out and its pods may still crash), so it is not enough. The step
// gate stops judging the step checks at exactly this condition and the label remover
// starts removing at it: one helper, so the two cannot drift.
func canaryFinished(ro *kruiserolloutv1beta1.Rollout) bool {
	switch ro.Status.Phase {
	case kruiserolloutv1beta1.RolloutPhaseHealthy, kruiserolloutv1beta1.RolloutPhaseDisabled:
		return true
	}
	return false
}

// rolloutIdle is whether a Kruise Rollout is in no canary, so Kruise is not going to put
// its batch label on pods any more and nothing judges the step checks: the canary is
// finished (Healthy or Disabled). Anything else (Initial, Progressing, a Completed last
// step, Terminating, Disabling) is left alone.
func rolloutIdle(ro *kruiserolloutv1beta1.Rollout) bool { return canaryFinished(ro) }

// removeBatchLabels removes Kruise's rollouts.kruise.io/rollout-batch-id label from
// the pods the Kruise Rollout's workload owns, once the rollout is idle. Kruise leaves
// the label on the pods of the last batch for good; nothing in kuberik wants it after
// the canary. It acts only on a Kruise Rollout a kuberik Rollout manages (the lookup
// the gate uses). It is level-triggered and idempotent: a pod without the label is
// never touched, no other label or annotation is, and rollouts.kruise.io/rollout-id
// stays (Kruise's optional RolloutHistory reads the batch label after a rollout, so a
// user of RolloutHistory will find it gone). Pods are never touched while a canary is in
// progress: Kruise would put it back.
//
// A pod is the workload's only when its controller chain leads to it (Pod, then
// ReplicaSet, then Deployment; or Pod then the StatefulSet, DaemonSet or CloneSet), never
// by label selector alone: two workloads of a namespace may have overlapping selectors,
// and one of them may be mid-canary. Pods are listed live (the manager caches no pods,
// and a cluster-wide pod cache is not worth this); the Rollout is read again live just
// before the first patch.
func (r *RolloutReconciler) removeBatchLabels(ctx context.Context, ro *kruiserolloutv1beta1.Rollout) (int, error) {
	if !rolloutIdle(ro) {
		return 0, nil
	}
	kr, err := findKuberikRollout(ctx, r.Client, ro, r.gate().findKuberikRolloutForKustomization)
	if err != nil || kr == nil {
		return 0, err
	}
	wl, selector, err := r.workload(ctx, ro)
	if err != nil || wl == nil {
		return 0, err
	}
	has, err := labels.NewRequirement(batchIDLabel, selection.Exists, nil)
	if err != nil {
		return 0, err
	}
	var pods corev1.PodList
	if err := r.reader().List(ctx, &pods, client.InNamespace(ro.Namespace),
		client.MatchingLabelsSelector{Selector: selector.Add(*has)}); err != nil {
		return 0, err
	}
	removed := 0
	replicaSets := map[string]bool{} // namespace/name -> controlled by the workload
	for i := range pods.Items {
		p := &pods.Items[i]
		if _, ok := p.Labels[batchIDLabel]; !ok || !p.DeletionTimestamp.IsZero() {
			continue
		}
		owned, err := r.ownedBy(ctx, p, wl, replicaSets)
		if err != nil {
			return removed, err
		}
		if !owned {
			continue
		}
		// A canary may have started since the list, or since the previous pod: Kruise puts
		// the label on, and on a workload whose pods keep their name (StatefulSet, CloneSet
		// in place) the pod listed above may be the one it just labelled. Read the Rollout
		// again before every patch.
		var live kruiserolloutv1beta1.Rollout
		if err := r.reader().Get(ctx, client.ObjectKeyFromObject(ro), &live); err != nil {
			return removed, client.IgnoreNotFound(err)
		}
		if !rolloutIdle(&live) {
			return removed, nil
		}
		// And the patch is only good for the pod as listed: same UID, same resourceVersion.
		// A pod relabelled in between is another write, and the patch is refused (409).
		patch, _ := json.Marshal(map[string]any{metadataKey: map[string]any{
			"uid": p.UID, "resourceVersion": p.ResourceVersion,
			"labels": map[string]any{batchIDLabel: nil}}})
		if err := r.Patch(ctx, p, client.RawPatch(types.MergePatchType, patch)); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			if apierrors.IsConflict(err) {
				// Changed since it was listed: the reconcile is retried with its backoff and
				// lists the pods again.
				return removed, fmt.Errorf("pod %s/%s changed since it was listed: %w", p.Namespace, p.Name, err)
			}
			return removed, fmt.Errorf("pod %s/%s: %w", p.Namespace, p.Name, err)
		}
		removed++
	}
	return removed, nil
}

// ownedBy says whether the workload controls the pod, directly or through a ReplicaSet.
// replicaSets caches the ReplicaSets looked at (namespace/name).
func (r *RolloutReconciler) ownedBy(ctx context.Context, pod *corev1.Pod, wl *unstructured.Unstructured, replicaSets map[string]bool) (bool, error) {
	owner := metav1.GetControllerOf(pod)
	if owner == nil {
		return false, nil
	}
	if owner.UID == wl.GetUID() {
		return true, nil
	}
	if owner.Kind != "ReplicaSet" {
		return false, nil
	}
	key := pod.Namespace + "/" + owner.Name
	if v, ok := replicaSets[key]; ok {
		return v, nil
	}
	var rs appsv1.ReplicaSet
	if err := r.reader().Get(ctx, client.ObjectKey{Namespace: pod.Namespace, Name: owner.Name}, &rs); err != nil {
		if apierrors.IsNotFound(err) {
			replicaSets[key] = false
			return false, nil
		}
		return false, err
	}
	rsOwner := metav1.GetControllerOf(&rs)
	ok := rsOwner != nil && rsOwner.UID == wl.GetUID()
	replicaSets[key] = ok
	return ok, nil
}

// batchLabelWorkloads are the workload kinds the controller's RBAC lets it read (the
// kubebuilder:rbac markers of RolloutReconciler), by API group. A Kruise Rollout whose
// workloadRef is another kind is left alone: reading it would only be Forbidden, and the
// reconcile would retry for ever.
var batchLabelWorkloads = map[string]map[string]bool{
	"apps":           {"Deployment": true, "StatefulSet": true, "DaemonSet": true},
	"apps.kruise.io": {"CloneSet": true, "StatefulSet": true, "DaemonSet": true},
}

// workload is the Kruise Rollout's workload (a kind of batchLabelWorkloads) and its pod
// selector. nil when the workload is of another kind, is not there or has no usable
// selector.
func (r *RolloutReconciler) workload(ctx context.Context, ro *kruiserolloutv1beta1.Rollout) (*unstructured.Unstructured, labels.Selector, error) {
	ref := ro.Spec.WorkloadRef
	if ref.Name == "" || ref.Kind == "" {
		return nil, nil, nil
	}
	gv, err := schema.ParseGroupVersion(ref.APIVersion)
	if err != nil {
		return nil, nil, nil
	}
	if !batchLabelWorkloads[gv.Group][ref.Kind] {
		return nil, nil, nil
	}
	var w unstructured.Unstructured
	w.SetGroupVersionKind(gv.WithKind(ref.Kind))
	if err := r.reader().Get(ctx, client.ObjectKey{Namespace: ro.Namespace, Name: ref.Name}, &w); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	raw, found, err := unstructured.NestedMap(w.Object, "spec", "selector")
	if err != nil || !found {
		return nil, nil, nil
	}
	var ls metav1.LabelSelector
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(raw, &ls); err != nil {
		return nil, nil, nil
	}
	if len(ls.MatchLabels) == 0 && len(ls.MatchExpressions) == 0 {
		return nil, nil, nil // an empty selector would select every pod of the namespace
	}
	sel, err := metav1.LabelSelectorAsSelector(&ls)
	if err != nil {
		return nil, nil, nil
	}
	return &w, sel, nil
}
