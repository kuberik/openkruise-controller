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
	"fmt"
	"strconv"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	rolloutv1alpha1 "github.com/kuberik/openkruise-controller/api/v1alpha1"
	kuberikrolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
	"github.com/kuberik/rollout-controller/pkg/producer"
	kruiserolloutv1beta1 "github.com/openkruise/kruise-rollout-api/rollouts/v1beta1"
)

// RolloutStepCheckReconciler generates the check of one step of a Kruise Rollout.
//
// A RolloutStepCheck becomes ONE ResourceHealthCheck of the same name and namespace
// (owned by it) whose target is the pods of the Kruise Rollout's workload (its pod
// selector, from workloadRef) with the batch label of the step; rollout-controller's
// ResourceHealthCheck generator then makes the HealthCheck (class kstatus) that its
// kstatus provider evaluates. There is no second provider implementation: the pod rules,
// the failure confirmation, the identity of what runs and the bake rule are the ones of
// every other pod check.
//
// Labels and annotations are copied like every other producer's (without bookkeeping keys),
// next to the controller's own (rolloutv1alpha1.StepCheck*Label). A kuberik Rollout that
// selects them selects the check: with no canary pods it observes nothing, which is not
// applicable (pkg/bake), so a first deploy or a rollback never waits on it.
type RolloutStepCheckReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	// Reader reads the workload live (the manager's API reader); nil uses Client.
	Reader client.Reader
}

// +kubebuilder:rbac:groups=rollout.kuberik.com,resources=rolloutstepchecks,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=rollout.kuberik.com,resources=rolloutstepchecks/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=rollout.kuberik.com,resources=rolloutstepchecks/finalizers,verbs=update
// +kubebuilder:rbac:groups=kuberik.com,resources=resourcehealthchecks,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=rollouts.kruise.io,resources=rollouts,verbs=get;list;watch
// +kubebuilder:rbac:groups=apps,resources=deployments;statefulsets;daemonsets;replicasets,verbs=get
// +kubebuilder:rbac:groups=apps.kruise.io,resources=clonesets;statefulsets;daemonsets,verbs=get

func (r *RolloutStepCheckReconciler) reader() client.Reader {
	if r.Reader != nil {
		return r.Reader
	}
	return r.Client
}

// Reconcile generates the ResourceHealthCheck of one RolloutStepCheck.
func (r *RolloutStepCheckReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	rsc := &rolloutv1alpha1.RolloutStepCheck{}
	if err := r.Get(ctx, req.NamespacedName, rsc); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, r.cleanup(ctx, req.NamespacedName)
		}
		return ctrl.Result{}, err
	}
	if !rsc.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	var ro kruiserolloutv1beta1.Rollout
	if err := r.Get(ctx, client.ObjectKey{Namespace: rsc.Namespace, Name: rsc.Spec.RolloutName}, &ro); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, r.setReady(ctx, rsc, metav1.ConditionFalse, rolloutv1alpha1.ReasonRolloutNotFound,
				fmt.Sprintf("Kruise Rollout %s not found in this namespace", rsc.Spec.RolloutName), "")
		}
		return ctrl.Result{}, err
	}
	steps := 0
	if ro.Spec.Strategy.Canary != nil {
		steps = len(ro.Spec.Strategy.Canary.Steps)
	}
	if int(rsc.Spec.StepIndex) > steps {
		return ctrl.Result{}, r.setReady(ctx, rsc, metav1.ConditionFalse, rolloutv1alpha1.ReasonStepOutOfRange,
			fmt.Sprintf("step %d, but Kruise Rollout %s has %d canary step(s)", rsc.Spec.StepIndex, ro.Name, steps), "")
	}
	sel, why := r.workloadSelector(ctx, &ro)
	if sel == nil {
		return ctrl.Result{}, r.setReady(ctx, rsc, metav1.ConditionFalse, rolloutv1alpha1.ReasonWorkloadSelectorUnknown, why, "")
	}

	// The name is the RolloutStepCheck's, for the ResourceHealthCheck and its HealthCheck.
	// Something else of that name is not ours to rewrite.
	rhc := &kuberikrolloutv1alpha1.ResourceHealthCheck{ObjectMeta: metav1.ObjectMeta{Name: rsc.Name, Namespace: rsc.Namespace}}
	if err := r.Get(ctx, client.ObjectKeyFromObject(rhc), rhc); err == nil {
		if !metav1.IsControlledBy(rhc, rsc) {
			return ctrl.Result{}, r.setReady(ctx, rsc, metav1.ConditionFalse, rolloutv1alpha1.ReasonNameConflict,
				fmt.Sprintf("ResourceHealthCheck %s exists and is not controlled by this RolloutStepCheck", rhc.Name), "")
		}
	} else if !apierrors.IsNotFound(err) {
		return ctrl.Result{}, err
	} else {
		hc := &kuberikrolloutv1alpha1.HealthCheck{}
		if err := r.Get(ctx, client.ObjectKeyFromObject(rsc), hc); err == nil {
			return ctrl.Result{}, r.setReady(ctx, rsc, metav1.ConditionFalse, rolloutv1alpha1.ReasonNameConflict,
				fmt.Sprintf("HealthCheck %s exists and is not generated for this RolloutStepCheck", hc.Name), "")
		} else if !apierrors.IsNotFound(err) {
			return ctrl.Result{}, err
		}
	}

	matchLabels := map[string]string{}
	for k, v := range sel.MatchLabels {
		matchLabels[k] = v
	}
	matchLabels[kuberikrolloutv1alpha1.KruiseBatchIDLabel] = strconv.Itoa(int(rsc.Spec.StepIndex))
	rhc = &kuberikrolloutv1alpha1.ResourceHealthCheck{ObjectMeta: metav1.ObjectMeta{Name: rsc.Name, Namespace: rsc.Namespace}}
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, rhc, func() error {
		if err := controllerutil.SetControllerReference(rsc, rhc, r.Scheme); err != nil {
			return err
		}
		// Like every producer: labels and annotations are the RolloutStepCheck's (without
		// bookkeeping keys), plus the controller's own labels, which a user label cannot override.
		// A kuberik Rollout that selects app: api selects this check too, on purpose: a check
		// that observes nothing (no canary pods) is not applicable and never blocks it.
		labels, annotations := producer.Metadata(rsc.Labels, rsc.Annotations)
		labels[rolloutv1alpha1.StepCheckLabel] = rsc.Name
		labels[rolloutv1alpha1.StepCheckRolloutLabel] = rsc.Spec.RolloutName
		labels[rolloutv1alpha1.StepCheckIndexLabel] = strconv.Itoa(int(rsc.Spec.StepIndex))
		rhc.Labels = labels
		if len(annotations) == 0 {
			annotations = nil
		}
		rhc.Annotations = annotations
		rhc.Spec.Target = kuberikrolloutv1alpha1.ResourceTarget{
			Kind:     podKind,
			Selector: &metav1.LabelSelector{MatchLabels: matchLabels, MatchExpressions: sel.MatchExpressions},
		}
		rhc.Spec.Bake = rsc.Spec.Bake.DeepCopy()
		return nil
	}); err != nil {
		return ctrl.Result{}, err
	}
	log.V(1).Info("ResourceHealthCheck generated for the step", "name", rhc.Name, "step", rsc.Spec.StepIndex)
	return ctrl.Result{}, r.setReady(ctx, rsc, metav1.ConditionTrue, rolloutv1alpha1.ReasonStepCheckReady,
		fmt.Sprintf("HealthCheck %s watches the pods of step %d of %s", rsc.Name, rsc.Spec.StepIndex, ro.Name), rsc.Name)
}

// cleanup removes what a deleted RolloutStepCheck generated, by the marker label and the
// owner (the garbage collector does the same later; this makes it independent of it).
func (r *RolloutStepCheckReconciler) cleanup(ctx context.Context, key client.ObjectKey) error {
	rhc := &kuberikrolloutv1alpha1.ResourceHealthCheck{}
	if err := r.Get(ctx, key, rhc); err != nil {
		return client.IgnoreNotFound(err)
	}
	owner := metav1.GetControllerOf(rhc)
	if owner == nil || owner.Kind != "RolloutStepCheck" || owner.Name != key.Name {
		return nil
	}
	return client.IgnoreNotFound(r.Delete(ctx, rhc))
}

// workloadSelector is the pod selector of the Kruise Rollout's workload; nil with a reason
// when it cannot be had (the workload is missing, or has no usable selector: an empty
// selector would select every pod of the namespace).
func (r *RolloutStepCheckReconciler) workloadSelector(ctx context.Context, ro *kruiserolloutv1beta1.Rollout) (*metav1.LabelSelector, string) {
	ref := ro.Spec.WorkloadRef
	if ref.Name == "" || ref.Kind == "" {
		return nil, fmt.Sprintf("Kruise Rollout %s has no workloadRef", ro.Name)
	}
	gv, err := schema.ParseGroupVersion(ref.APIVersion)
	if err != nil {
		return nil, fmt.Sprintf("workloadRef apiVersion %q: %v", ref.APIVersion, err)
	}
	var w unstructured.Unstructured
	w.SetGroupVersionKind(gv.WithKind(ref.Kind))
	if err := r.reader().Get(ctx, client.ObjectKey{Namespace: ro.Namespace, Name: ref.Name}, &w); err != nil {
		return nil, fmt.Sprintf("workload %s %s: %v", ref.Kind, ref.Name, err)
	}
	raw, found, err := unstructured.NestedMap(w.Object, "spec", "selector")
	if err != nil || !found {
		return nil, fmt.Sprintf("workload %s %s has no spec.selector", ref.Kind, ref.Name)
	}
	var ls metav1.LabelSelector
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(raw, &ls); err != nil {
		return nil, fmt.Sprintf("workload %s %s: spec.selector: %v", ref.Kind, ref.Name, err)
	}
	if len(ls.MatchLabels) == 0 && len(ls.MatchExpressions) == 0 {
		return nil, fmt.Sprintf("workload %s %s has an empty spec.selector", ref.Kind, ref.Name)
	}
	return &ls, ""
}

func (r *RolloutStepCheckReconciler) setReady(ctx context.Context, rsc *rolloutv1alpha1.RolloutStepCheck, status metav1.ConditionStatus, reason, msg, hcName string) error {
	before := rsc.Status.DeepCopy()
	rsc.Status.HealthCheckName = hcName
	meta.SetStatusCondition(&rsc.Status.Conditions, metav1.Condition{
		Type: rolloutv1alpha1.StepCheckReady, Status: status, Reason: reason, Message: msg, ObservedGeneration: rsc.Generation,
	})
	if equality.Semantic.DeepEqual(before, &rsc.Status) {
		return nil
	}
	return r.Status().Update(ctx, rsc)
}

// findStepChecksForRollout maps a Kruise Rollout to the RolloutStepChecks that name it.
func (r *RolloutStepCheckReconciler) findStepChecksForRollout(ctx context.Context, o client.Object) []reconcile.Request {
	var list rolloutv1alpha1.RolloutStepCheckList
	if err := r.List(ctx, &list, client.InNamespace(o.GetNamespace())); err != nil {
		return nil
	}
	var out []reconcile.Request
	for _, c := range list.Items {
		if c.Spec.RolloutName == o.GetName() {
			out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&c)})
		}
	}
	return out
}

// SetupWithManager sets up the controller with the Manager.
func (r *RolloutStepCheckReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&rolloutv1alpha1.RolloutStepCheck{}).
		Owns(&kuberikrolloutv1alpha1.ResourceHealthCheck{}).
		// The Kruise Rollout appearing, or its steps or workload changing, decides the status.
		Watches(&kruiserolloutv1beta1.Rollout{}, handler.EnqueueRequestsFromMapFunc(r.findStepChecksForRollout)).
		Named("rolloutstepcheck").
		Complete(r)
}
