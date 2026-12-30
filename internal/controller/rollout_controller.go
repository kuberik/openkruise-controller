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
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	kruiserolloutv1beta1 "github.com/openkruise/kruise-rollout-api/rollouts/v1beta1"
)

// RolloutReconciler reconciles a Kruise Rollout for one thing the step gate does not
// do: removing Kruise's batch label (rollouts.kruise.io/rollout-batch-id) from the pods
// of its workload once the rollout is idle and a kuberik Rollout manages it (batchlabel.go). Level-triggered and idempotent.
type RolloutReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	// Reader reads pods, workloads and ReplicaSets live (the manager's API reader; the
	// manager caches no pods and a cluster-wide pod cache is not worth this); nil uses Client.
	Reader client.Reader
}

// +kubebuilder:rbac:groups=rollouts.kruise.io,resources=rollouts,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=pods,verbs=list;patch
// +kubebuilder:rbac:groups=apps,resources=deployments;statefulsets;daemonsets;replicasets,verbs=get
// +kubebuilder:rbac:groups=kuberik.com,resources=rollouts,verbs=get;list;watch
// +kubebuilder:rbac:groups=kustomize.toolkit.fluxcd.io,resources=kustomizations,verbs=get;list;watch
// +kubebuilder:rbac:groups=source.toolkit.fluxcd.io,resources=ocirepositories,verbs=get;list;watch
// +kubebuilder:rbac:groups=apps.kruise.io,resources=clonesets;statefulsets;daemonsets,verbs=get

// batchLabelRecheck is how long after removing a label the pods are looked at again,
// in case Kruise's last patch of the rollout landed after it.
const batchLabelRecheck = 15 * time.Second

// gate gives access to the step gate's lookup of the kuberik Rollout of a Kruise Rollout.
func (r *RolloutReconciler) gate() *RolloutStepGateReconciler {
	return &RolloutStepGateReconciler{Client: r.Client, Scheme: r.Scheme}
}

func (r *RolloutReconciler) reader() client.Reader {
	if r.Reader != nil {
		return r.Reader
	}
	return r.Client
}

// Reconcile removes the batch label of the pods of an idle Kruise Rollout.
func (r *RolloutReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	var ro kruiserolloutv1beta1.Rollout
	if err := r.Get(ctx, req.NamespacedName, &ro); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !ro.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	removed, err := r.removeBatchLabels(ctx, &ro)
	if err != nil {
		log.Error(err, "removing the batch label")
		return ctrl.Result{RequeueAfter: 5 * time.Second}, err
	}
	if removed > 0 {
		log.Info("Removed Kruise's batch label from the pods of an idle rollout", "pods", removed)
		return ctrl.Result{RequeueAfter: batchLabelRecheck}, nil
	}
	return ctrl.Result{}, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *RolloutReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&kruiserolloutv1beta1.Rollout{}).
		Named("batchlabel").
		Complete(r)
}
