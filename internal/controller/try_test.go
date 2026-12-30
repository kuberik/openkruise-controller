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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	kruiserolloutv1beta1 "github.com/openkruise/kruise-rollout-api/rollouts/v1beta1"

	rolloutv1alpha1 "github.com/kuberik/openkruise-controller/api/v1alpha1"
)

// A try is the pair (deployment, attempt of that deployment): every deployment starts at attempt 1,
// so attempt alone says nothing about order across deployments.
var _ = Describe("try pair (deployment, attempt)", func() {
	It("orders lexicographically: a new deployment at attempt 1 is later than attempt 3 of the one before", func() {
		Expect(Try{40, 3}.Less(Try{41, 1})).To(BeTrue())
		Expect(Try{41, 1}.Less(Try{40, 3})).To(BeFalse())
		Expect(Try{41, 1}.Less(Try{41, 2})).To(BeTrue())
		Expect(Try{41, 2}.Less(Try{41, 2})).To(BeFalse())
	})

	It("round-trips through its annotation form, and rejects anything else", func() {
		t, ok := parseTry(Try{41, 2}.String())
		Expect(ok).To(BeTrue())
		Expect(t).To(Equal(Try{41, 2}))
		_, ok = parseTry("5")
		Expect(ok).To(BeFalse())
	})

	It("reads the try of a marker, and none from a message without one", func() {
		t, ok := tryOfMessage("tests failed " + attemptMarker(Try{40, 3}))
		Expect(ok).To(BeTrue())
		Expect(t).To(Equal(Try{40, 3}))
		_, ok = tryOfMessage("tests failed (attempt 3)")
		Expect(ok).To(BeFalse())
		Expect(staleForTry("tests failed", Try{41, 1})).To(BeFalse(), "a message from before the markers is never stale")
	})

	It("ignores a stall or bake failure written for (40,3) once (41,1) is current, and keeps one for the current pair", func() {
		stalled := &kruiserolloutv1beta1.Rollout{Status: kruiserolloutv1beta1.RolloutStatus{Conditions: []kruiserolloutv1beta1.RolloutCondition{{
			Type: "Stalled", Status: corev1.ConditionTrue, Message: "tests failed " + attemptMarker(Try{40, 3}),
		}}}}
		Expect(stalledStaleForTry(stalled, Try{41, 1})).To(BeTrue(), "a stall of (40,3) is not (41,1)'s")
		Expect(stalledStaleForTry(stalled, Try{40, 3})).To(BeFalse())
		Expect(stalledStaleForTry(stalled, Try{40, 2})).To(BeTrue())
		Expect(staleForTry("bake failed "+attemptMarker(Try{41, 1}), Try{41, 1})).To(BeFalse())
		Expect(staleForTry("bake failed "+attemptMarker(Try{41, 1}), Try{41, 2})).To(BeTrue(), "retry of 41 is (41,2)")
		Expect(staleForTry("no marker", Try{41, 1})).To(BeFalse())
	})
})

var _ = Describe("RolloutTest and gate across deployments", func() {
	var (
		ctx context.Context
		f   *retryFixture
	)
	BeforeEach(func() {
		ctx = context.Background()
		f = newRetryFixture(ctx)
	})
	AfterEach(func() { f.cleanup(ctx) })

	setTry := func(dep, attempt int64) {
		GinkgoHelper()
		f.setHistory(ctx, attempt, "", nil)
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: f.kuberikRollout.Name, Namespace: f.ns}, f.kuberikRollout)).To(Succeed())
		f.kuberikRollout.Status.History[0].ID = &dep
		Expect(k8sClient.Status().Update(ctx, f.kuberikRollout)).To(Succeed())
	}
	reconcileTest := func(times int) {
		GinkgoHelper()
		for i := 0; i < times; i++ {
			_, err := f.testReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(f.rolloutTest)})
			Expect(err).NotTo(HaveOccurred())
		}
	}
	get := func() *rolloutv1alpha1.RolloutTest {
		GinkgoHelper()
		var rt rolloutv1alpha1.RolloutTest
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(f.rolloutTest), &rt)).To(Succeed())
		return &rt
	}

	It("a new deployment at attempt 1 after a retried deployment resets the test and is not treated as older", func() {
		setTry(40, 3)
		reconcileTest(3)
		rt := get()
		Expect(observedTry(rt)).To(Equal(Try{40, 3}))
		Expect(rt.Labels).To(HaveKeyWithValue(DeploymentLabel, "40"))

		setTry(41, 1)
		reconcileTest(3)
		rt = get()
		Expect(observedTry(rt)).To(Equal(Try{41, 1}), "attempt 1 of deployment 41 is later than attempt 3 of 40")
		Expect(rt.Labels).To(HaveKeyWithValue(AttemptLabel, "1"))
		Expect(rt.Labels).To(HaveKeyWithValue(DeploymentLabel, "41"))
		var l batchv1.JobList
		Expect(k8sClient.List(ctx, &l, client.InNamespace(f.ns))).To(Succeed())
		Expect(l.Items).To(HaveLen(1))
		Expect(labelTry(l.Items[0].Labels)).To(Equal(Try{41, 1}), "no Job of (40,3) is left")
	})

	It("a retry of deployment 41 gives (41,2) and resets the test", func() {
		setTry(41, 1)
		reconcileTest(3)
		Expect(observedTry(get())).To(Equal(Try{41, 1}))
		setTry(41, 2)
		reconcileTest(3)
		Expect(observedTry(get())).To(Equal(Try{41, 2}))
	})

	It("a test ahead of a stale read of the kuberik Rollout waits: (41,1) is not reset back to (40,3)", func() {
		setTry(41, 1)
		reconcileTest(3)
		Expect(observedTry(get())).To(Equal(Try{41, 1}))
		setTry(40, 3) // a stale view of the kuberik Rollout
		reconcileTest(2)
		Expect(observedTry(get())).To(Equal(Try{41, 1}))
	})

})
