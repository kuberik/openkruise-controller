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
	"errors"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	kruiserolloutv1beta1 "github.com/openkruise/kruise-rollout-api/rollouts/v1beta1"
)

// Kruise leaves rollouts.kruise.io/rollout-batch-id on the pods of the last batch; the
// controller removes it once the rollout is over.
var _ = Describe("Batch label removal", func() {
	var (
		ctx context.Context
		f   *retryFixture
		r   *RolloutReconciler
	)
	// deployment creates a Deployment, and a ReplicaSet it controls (what its pods hang off).
	rsOf := map[string]*appsv1.ReplicaSet{}
	deployment := func(name string, sel map[string]string) {
		GinkgoHelper()
		replicas := int32(0)
		d := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: f.ns},
			Spec: appsv1.DeploymentSpec{
				Replicas: &replicas,
				Selector: &metav1.LabelSelector{MatchLabels: sel},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: sel},
					Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "busybox"}}},
				},
			},
		}
		Expect(k8sClient.Create(ctx, d)).To(Succeed())
		yes := true
		rs := &appsv1.ReplicaSet{
			ObjectMeta: metav1.ObjectMeta{Name: name + "-rs", Namespace: f.ns, OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "apps/v1", Kind: "Deployment", Name: name, UID: d.UID, Controller: &yes}}},
			Spec: appsv1.ReplicaSetSpec{Replicas: &replicas, Selector: &metav1.LabelSelector{MatchLabels: sel}, Template: d.Spec.Template},
		}
		Expect(k8sClient.Create(ctx, rs)).To(Succeed())
		rsOf[name] = rs
	}
	BeforeEach(func() {
		ctx = context.Background()
		f = newRetryFixture(ctx)
		r = &RolloutReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		rsOf = map[string]*appsv1.ReplicaSet{}
		deployment("app", map[string]string{"app": "api"})
	})
	AfterEach(func() { f.cleanup(ctx) })

	// pod creates a pod of the Deployment's ReplicaSet (owner ""-> no controller at all).
	podOf := func(owner, name string, lbl map[string]string) {
		GinkgoHelper()
		var refs []metav1.OwnerReference
		if rs := rsOf[owner]; rs != nil {
			yes := true
			refs = []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: rs.Name, UID: rs.UID, Controller: &yes}}
		}
		Expect(k8sClient.Create(ctx, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: f.ns, Labels: lbl, OwnerReferences: refs},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "busybox"}}},
		})).To(Succeed())
	}
	pod := func(name string, lbl map[string]string) { podOf("app", name, lbl) }
	labelsOf := func(name string) map[string]string {
		GinkgoHelper()
		var p corev1.Pod
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: f.ns, Name: name}, &p)).To(Succeed())
		return p.Labels
	}
	setPhase := func(phase kruiserolloutv1beta1.RolloutPhase, canary bool) {
		GinkgoHelper()
		k := f.kruise(ctx)
		k.Status.Phase = phase
		if !canary {
			k.Status.CanaryStatus = nil
		}
		Expect(k8sClient.Status().Update(ctx, k)).To(Succeed())
	}
	run := func() int {
		GinkgoHelper()
		var ro kruiserolloutv1beta1.Rollout
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(f.kruiseRollout), &ro)).To(Succeed())
		n, err := r.removeBatchLabels(ctx, &ro)
		Expect(err).NotTo(HaveOccurred())
		return n
	}
	batched := map[string]string{"app": "api", batchIDLabel: "2", "rollouts.kruise.io/rollout-id": "abc", "extra": "keep"}

	It("removes the label when the rollout is idle, and only that label", func() {
		pod("p1", batched)
		pod("p2", map[string]string{"app": "api"})
		setPhase(kruiserolloutv1beta1.RolloutPhaseHealthy, false)
		Expect(run()).To(Equal(1))
		Expect(labelsOf("p1")).To(Equal(map[string]string{"app": "api", "rollouts.kruise.io/rollout-id": "abc", "extra": "keep"}))
		Expect(labelsOf("p2")).To(Equal(map[string]string{"app": "api"}))
	})

	It("is idempotent", func() {
		pod("p1", batched)
		setPhase(kruiserolloutv1beta1.RolloutPhaseHealthy, false)
		Expect(run()).To(Equal(1))
		Expect(run()).To(Equal(0))
		Expect(labelsOf("p1")).NotTo(HaveKey(batchIDLabel))
	})

	It("leaves it while the final step is Completed (the gate still judges the step checks), removes it when the rollout is disabled", func() {
		pod("p1", batched)
		k := f.kruise(ctx)
		k.Status.Phase = kruiserolloutv1beta1.RolloutPhaseProgressing
		k.Status.CanaryStatus.CurrentStepState = kruiserolloutv1beta1.CanaryStepStateCompleted
		Expect(k8sClient.Status().Update(ctx, k)).To(Succeed())
		Expect(run()).To(Equal(0))
		Expect(labelsOf("p1")).To(HaveKey(batchIDLabel))
		setPhase(kruiserolloutv1beta1.RolloutPhaseDisabled, false)
		Expect(run()).To(Equal(1))
		pod("p2", batched)
		setPhase(kruiserolloutv1beta1.RolloutPhaseDisabled, false)
		Expect(run()).To(Equal(1))
	})

	It("leaves the pods alone during a canary", func() {
		pod("p1", batched)
		setPhase(kruiserolloutv1beta1.RolloutPhaseProgressing, true) // paused at step 1
		Expect(run()).To(Equal(0))
		Expect(labelsOf("p1")).To(HaveKey(batchIDLabel))
	})

	It("leaves the pods of an overlapping workload that is mid-canary alone (ownership, not the selector)", func() {
		deployment("worker", map[string]string{"app": "api", "component": "worker"})
		podOf("app", "web-1", batched)
		podOf("worker", "worker-1", map[string]string{"app": "api", "component": "worker", batchIDLabel: "1"})
		podOf("", "stray", map[string]string{"app": "api", batchIDLabel: "1"})
		setPhase(kruiserolloutv1beta1.RolloutPhaseHealthy, false)
		Expect(run()).To(Equal(1))
		Expect(labelsOf("web-1")).NotTo(HaveKey(batchIDLabel))
		Expect(labelsOf("worker-1")).To(HaveKey(batchIDLabel), "the other workload's canary pod")
		Expect(labelsOf("stray")).To(HaveKey(batchIDLabel), "no controller: not the workload's")
	})

	It("acts only on a Kruise Rollout a kuberik Rollout manages", func() {
		pod("p1", batched)
		setPhase(kruiserolloutv1beta1.RolloutPhaseHealthy, false)
		Expect(k8sClient.Delete(ctx, f.kustomization)).To(Succeed())
		Expect(run()).To(Equal(0))
		Expect(labelsOf("p1")).To(HaveKey(batchIDLabel))
	})

	It("leaves the pods of other workloads alone", func() {
		pod("other", map[string]string{"app": "other", batchIDLabel: "1"})
		setPhase(kruiserolloutv1beta1.RolloutPhaseHealthy, false)
		Expect(run()).To(Equal(0))
		Expect(labelsOf("other")).To(HaveKey(batchIDLabel))
	})

	It("does nothing when the workload is gone", func() {
		pod("p1", batched)
		Expect(k8sClient.Delete(ctx, &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: f.ns}})).To(Succeed())
		setPhase(kruiserolloutv1beta1.RolloutPhaseHealthy, false)
		Expect(run()).To(Equal(0))
		Expect(labelsOf("p1")).To(HaveKey(batchIDLabel))
	})

	It("leaves a Rollout whose workload is a kind it has no RBAC for, without reading it", func() {
		pod("p1", batched)
		setPhase(kruiserolloutv1beta1.RolloutPhaseHealthy, false)
		k := f.kruise(ctx)
		k.Spec.WorkloadRef = kruiserolloutv1beta1.ObjectRef{APIVersion: "example.com/v1", Kind: "Widget", Name: "app"}
		Expect(k8sClient.Update(ctx, k)).To(Succeed())
		r.Reader = forbiddenReader{k8sClient}
		n, err := r.removeBatchLabels(ctx, k)
		Expect(err).NotTo(HaveOccurred(), "no Forbidden to retry on")
		Expect(n).To(Equal(0))
		Expect(labelsOf("p1")).To(HaveKey(batchIDLabel))
	})

	It("runs from Reconcile too", func() {
		pod("p1", batched)
		setPhase(kruiserolloutv1beta1.RolloutPhaseHealthy, false)
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(f.kruiseRollout)})
		Expect(err).NotTo(HaveOccurred())
		Expect(labelsOf("p1")).NotTo(HaveKey(batchIDLabel))
	})
})

// forbiddenReader answers every workload read Forbidden, as the API does for a kind outside the controller's RBAC.
type forbiddenReader struct{ client.Reader }

func (forbiddenReader) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	return apierrors.NewForbidden(schema.GroupResource{Resource: "widgets"}, key.Name, errors.New("no RBAC"))
}
