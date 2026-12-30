package controller

// A paused Kruise step is continued by the step gate only when the user configured something
// for THAT step (a RolloutTest, a RolloutStepCheck or a pod check naming the batch, a legacy
// step annotation) and all of it is satisfied. A step with none of them is left alone.

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	k8sptr "k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	rolloutv1alpha1 "github.com/kuberik/openkruise-controller/api/v1alpha1"
	kuberikrolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
	kruiserolloutv1beta1 "github.com/openkruise/kruise-rollout-api/rollouts/v1beta1"
)

var _ = Describe("a paused step with nothing configured to continue it", func() {
	ctx := context.Background()
	var f *retryFixture
	var rsc *RolloutStepCheckReconciler

	BeforeEach(func() {
		f = newRetryFixture(ctx)
		rsc = &RolloutStepCheckReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Reader: k8sClient}
		kr := f.kuberik(ctx)
		kr.Status.History = []kuberikrolloutv1alpha1.DeploymentHistoryEntry{{Version: kuberikrolloutv1alpha1.VersionInfo{Tag: "1.0.0"},
			Timestamp: metav1.NewTime(time.Now().Add(-10 * time.Minute)), BakeStatus: k8sptr.To(kuberikrolloutv1alpha1.BakeStatusInProgress), Attempt: 1}}
		Expect(k8sClient.Status().Update(ctx, kr)).To(Succeed())
	})
	AfterEach(func() { f.cleanup(ctx) })

	key := func(name string) types.NamespacedName { return types.NamespacedName{Namespace: f.ns, Name: name} }
	deleteTest := func() {
		GinkgoHelper()
		Expect(k8sClient.Delete(ctx, f.rolloutTest)).To(Succeed())
	}
	passTest := func() {
		GinkgoHelper()
		t := &rolloutv1alpha1.RolloutTest{}
		Expect(k8sClient.Get(ctx, key(f.rolloutTest.Name), t)).To(Succeed())
		t.Status.Phase, t.Status.ObservedAttempt = rolloutv1alpha1.RolloutTestPhaseSucceeded, 1
		Expect(k8sClient.Status().Update(ctx, t)).To(Succeed())
	}
	// stepCheck creates a RolloutStepCheck for step 1 and the HealthCheck the generator would make of it.
	stepCheck := func() {
		GinkgoHelper()
		replicas := int32(0)
		sel := map[string]string{"app": "api"}
		Expect(k8sClient.Create(ctx, &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: f.ns},
			Spec: appsv1.DeploymentSpec{Replicas: &replicas, Selector: &metav1.LabelSelector{MatchLabels: sel},
				Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: sel},
					Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "busybox"}}}}},
		})).To(Succeed())
		Expect(k8sClient.Create(ctx, &rolloutv1alpha1.RolloutStepCheck{
			ObjectMeta: metav1.ObjectMeta{Name: "api-step-1", Namespace: f.ns},
			Spec:       rolloutv1alpha1.RolloutStepCheckSpec{RolloutName: f.kruiseRollout.Name, StepIndex: 1},
		})).To(Succeed())
		_, err := rsc.Reconcile(ctx, reconcile.Request{NamespacedName: key("api-step-1")})
		Expect(err).NotTo(HaveOccurred())
		rhc := &kuberikrolloutv1alpha1.ResourceHealthCheck{}
		Expect(k8sClient.Get(ctx, key("api-step-1"), rhc)).To(Succeed())
		lbl := map[string]string{}
		for k, v := range rhc.Labels {
			lbl[k] = v
		}
		lbl[kuberikrolloutv1alpha1.ResourceTargetKindLabel] = "Pod"
		lbl[kuberikrolloutv1alpha1.ResourceTargetBatchLabel] = "1"
		Expect(k8sClient.Create(ctx, &kuberikrolloutv1alpha1.HealthCheck{
			ObjectMeta: metav1.ObjectMeta{Name: "api-step-1", Namespace: f.ns, Labels: lbl},
			Spec: kuberikrolloutv1alpha1.HealthCheckSpec{Class: k8sptr.To("kstatus"), Bake: rhc.Spec.Bake,
				SourceRef: &kuberikrolloutv1alpha1.HealthCheckSourceRef{APIVersion: "kuberik.com/v1alpha1", Kind: "ResourceHealthCheck", Name: "api-step-1"}},
		})).To(Succeed())
	}
	// baked writes a fresh Healthy reading (the check has no bake length).
	baked := func() {
		GinkgoHelper()
		time.Sleep(1200 * time.Millisecond) // the reading must be later than the step's start
		hc := &kuberikrolloutv1alpha1.HealthCheck{}
		Expect(k8sClient.Get(ctx, key("api-step-1"), hc)).To(Succeed())
		now := metav1.Now()
		hc.Status.Status, hc.Status.HealthySince, hc.Status.LastChangeTime, hc.Status.LastEvaluatedTime = kuberikrolloutv1alpha1.HealthStatusHealthy, &now, &now, &now
		Expect(k8sClient.Status().Update(ctx, hc)).To(Succeed())
	}
	gate := func() reconcile.Result {
		GinkgoHelper()
		res, err := f.reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key(f.kruiseRollout.Name)})
		Expect(err).NotTo(HaveOccurred())
		return res
	}
	held := func() bool { return f.stepPauseSeconds(ctx) > 0 }

	It("is left alone over several reconciles: no approve, no write, no hot requeue", func() {
		deleteTest()
		gate()
		res := gate()
		before := f.kruise(ctx)
		for i := 0; i < 4; i++ {
			res = gate()
		}
		after := f.kruise(ctx)
		Expect(f.stepPauseSeconds(ctx)).To(Equal(int32(3600)), "Kruise's own pause duration is not touched")
		Expect(after.ResourceVersion).To(Equal(before.ResourceVersion), "nothing is written to the Kruise Rollout once the step's start is recorded")
		Expect(after.Status.CanaryStatus.CurrentStepState).To(BeEquivalentTo(testStepPaused))
		Expect(f.stalledReason(ctx)).To(BeEmpty())
		Expect(res.RequeueAfter).To(Equal(unconfiguredStepPoll))
	})

	It("a RolloutTest alone continues the step after it passed, and not before", func() {
		gate()
		gate()
		Expect(held()).To(BeTrue())
		passTest()
		gate()
		Expect(held()).To(BeFalse())
	})

	It("a RolloutStepCheck alone continues the step after it baked, and not before", func() {
		deleteTest()
		stepCheck()
		gate()
		gate()
		Expect(held()).To(BeTrue(), "not baked")
		baked()
		gate()
		Expect(held()).To(BeFalse())
	})

	It("both: the test and the step check must each be satisfied", func() {
		stepCheck()
		gate()
		baked()
		gate()
		Expect(held()).To(BeTrue(), "check baked, test not passed")
		passTest()
		gate()
		Expect(held()).To(BeFalse(), "both satisfied")
	})

	It("both: a passed test does not release a step whose check has not baked", func() {
		stepCheck()
		passTest()
		gate()
		gate()
		Expect(held()).To(BeTrue())
	})

	It("a RolloutStepCheck added while the bare step is paused is picked up, and the step continues after its bake", func() {
		deleteTest()
		gate()
		gate()
		Expect(held()).To(BeTrue())
		stepCheck()
		gate()
		Expect(held()).To(BeTrue(), "the new check has not baked")
		baked()
		gate()
		Expect(held()).To(BeFalse())
	})

	It("a legacy step-bake-time annotation still continues a step with no test, as before; with a step check too, both must be satisfied", func() {
		deleteTest()
		k := f.kruise(ctx)
		k.Annotations["rollout.kuberik.io/step-1-bake-time"] = "1s"
		Expect(k8sClient.Update(ctx, k)).To(Succeed())
		stepCheck()
		gate()
		gate()
		time.Sleep(1500 * time.Millisecond)
		gate()
		Expect(held()).To(BeTrue(), "the legacy timer has run but the step check has not baked")
		baked()
		gate() // ready now: the bake-time counts from here
		time.Sleep(1200 * time.Millisecond)
		gate()
		Expect(held()).To(BeFalse())
	})

	It("a failing kuberik Rollout still stalls the step while it is bare, and the step does not continue", func() {
		deleteTest()
		gate()
		kr := f.kuberik(ctx)
		kr.Status.History[0].BakeStatus = k8sptr.To(kuberikrolloutv1alpha1.BakeStatusFailed)
		end := metav1.NewTime(time.Now().Add(-time.Second))
		kr.Status.History[0].BakeEndTime = &end
		Expect(k8sClient.Status().Update(ctx, kr)).To(Succeed())
		gate()
		Expect(f.stalledReason(ctx)).To(Equal(stalledReasonRolloutFailed))
		Expect(held()).To(BeTrue())
	})

	It("a Completed last step with a test takes no action", func() {
		k := f.kruise(ctx)
		k.Status.CanaryStatus.CurrentStepState = kruiserolloutv1beta1.CanaryStepStateCompleted
		Expect(k8sClient.Status().Update(ctx, k)).To(Succeed())
		passTest()
		gate()
		gate()
		Expect(held()).To(BeTrue())
	})
})
