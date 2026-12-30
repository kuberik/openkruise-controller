package controller

// Event-order cases in the step gate and the label remover: a stall written for the failed
// attempt must not fail the retried one, a failure in the cutoff's second, pods crashing after
// the last step was let go, and the label remover stripping a running canary's label.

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
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	rolloutv1alpha1 "github.com/kuberik/openkruise-controller/api/v1alpha1"
	kuberikrolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
	kruiserolloutv1beta1 "github.com/openkruise/kruise-rollout-api/rollouts/v1beta1"
)

var _ = Describe("Event-order cases in the step gate", func() {
	ctx := context.Background()
	var f *retryFixture

	BeforeEach(func() { f = newRetryFixture(ctx) })
	AfterEach(func() { f.cleanup(ctx) })

	key := func() types.NamespacedName { return types.NamespacedName{Namespace: f.ns, Name: f.kruiseRollout.Name} }
	kruise := func() *kruiserolloutv1beta1.Rollout {
		GinkgoHelper()
		var k kruiserolloutv1beta1.Rollout
		Expect(k8sClient.Get(ctx, key(), &k)).To(Succeed())
		return &k
	}
	stalled := func() *kruiserolloutv1beta1.RolloutCondition {
		for _, c := range kruise().Status.Conditions {
			if c.Type == kruiserolloutv1beta1.RolloutConditionType("Stalled") && c.Status == corev1.ConditionTrue {
				c := c
				return &c
			}
		}
		return nil
	}
	reconcileGate := func(g *RolloutStepGateReconciler) reconcile.Result {
		GinkgoHelper()
		res, err := g.Reconcile(ctx, reconcile.Request{NamespacedName: key()})
		Expect(err).NotTo(HaveOccurred())
		return res
	}
	history := func(attempt int64, bake string, deployed time.Time, retryAt *time.Time) {
		GinkgoHelper()
		kr := &kuberikrolloutv1alpha1.Rollout{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: f.ns, Name: f.kuberikRollout.Name}, kr)).To(Succeed())
		e := kuberikrolloutv1alpha1.DeploymentHistoryEntry{
			Version: kuberikrolloutv1alpha1.VersionInfo{Tag: "1.0.0"}, Timestamp: metav1.NewTime(deployed),
			BakeStatus: &bake, Attempt: attempt, DeployKind: kuberikrolloutv1alpha1.DeployKindAutomatic,
		}
		if retryAt != nil {
			t := metav1.NewTime(*retryAt)
			e.LastRetryTimestamp = &t
		}
		kr.Status.History = []kuberikrolloutv1alpha1.DeploymentHistoryEntry{e}
		Expect(k8sClient.Status().Update(ctx, kr)).To(Succeed())
	}
	stepCheck := func() *kuberikrolloutv1alpha1.HealthCheck {
		GinkgoHelper()
		hc := &kuberikrolloutv1alpha1.HealthCheck{
			ObjectMeta: metav1.ObjectMeta{Name: "step-1", Namespace: f.ns, Labels: map[string]string{"app": gateLabel, kuberikrolloutv1alpha1.ResourceTargetKindLabel: "Pod", kuberikrolloutv1alpha1.ResourceTargetBatchLabel: "1"}},
			Spec: kuberikrolloutv1alpha1.HealthCheckSpec{Class: k8sptr.To("kstatus"),
				Bake: &kuberikrolloutv1alpha1.BakeSpec{Timeout: &metav1.Duration{Duration: time.Hour}}},
		}
		Expect(k8sClient.Create(ctx, hc)).To(Succeed())
		// the kuberik Rollout selects it (app=gateLabel): the pod checks it selects that name batch 1 gate step 1
		sel := &kuberikrolloutv1alpha1.Rollout{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: f.ns, Name: f.kuberikRollout.Name}, sel)).To(Succeed())
		sel.Spec.HealthCheckSelector = &kuberikrolloutv1alpha1.HealthCheckSelectorConfig{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": gateLabel}}}
		Expect(k8sClient.Update(ctx, sel)).To(Succeed())
		return hc
	}
	failCheck := func(hc *kuberikrolloutv1alpha1.HealthCheck, at time.Time) {
		GinkgoHelper()
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(hc), hc)).To(Succeed())
		t := metav1.NewTime(at)
		hc.Status.Status = kuberikrolloutv1alpha1.HealthStatusUnhealthy
		hc.Status.LastErrorTime, hc.Status.LastChangeTime, hc.Status.LastEvaluatedTime = &t, &t, &t
		Expect(k8sClient.Status().Update(ctx, hc)).To(Succeed())
	}
	// staleKuberik answers every read of the kuberik Rollout from a snapshot taken now.
	staleKuberik := func() client.Client {
		GinkgoHelper()
		wc, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
		Expect(err).NotTo(HaveOccurred())
		var snap kuberikrolloutv1alpha1.Rollout
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: f.ns, Name: f.kuberikRollout.Name}, &snap)).To(Succeed())
		return interceptor.NewClient(wc, interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if o, ok := obj.(*kuberikrolloutv1alpha1.Rollout); ok {
					snap.DeepCopyInto(o)
					return nil
				}
				return cl.Get(ctx, k, obj, opts...)
			},
			List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if l, ok := list.(*kuberikrolloutv1alpha1.RolloutList); ok {
					l.Items = []kuberikrolloutv1alpha1.Rollout{*snap.DeepCopy()}
					return nil
				}
				return cl.List(ctx, list, opts...)
			},
		})
	}

	// The 8-step trace: attempt 1 failed; the gate reads the kuberik Rollout (attempt 1);
	// the user retries (attempt 2); the gate, a moment later, stamps its stall.
	Describe("the retry lands between the gate's read and its stamp", func() {
		var hc *kuberikrolloutv1alpha1.HealthCheck
		var errAt, retryAt time.Time
		BeforeEach(func() {
			deployed := time.Now().Add(-10 * time.Minute)
			history(1, kuberikrolloutv1alpha1.BakeStatusInProgress, deployed, nil)
			hc = stepCheck()
			reconcileGate(f.reconciler) // records the step's start
			time.Sleep(1500 * time.Millisecond)
			errAt = time.Now().Truncate(time.Second)
			failCheck(hc, errAt)
		})

		It("drops the stall when the live read shows another attempt", func() {
			stale := staleKuberik() // attempt 1, as the gate read it
			retryAt = errAt.Add(time.Second)
			history(2, kuberikrolloutv1alpha1.BakeStatusDeploying, time.Now().Add(-10*time.Minute), &retryAt)
			g := &RolloutStepGateReconciler{Client: stale, Scheme: k8sClient.Scheme(), Reader: k8sClient}
			res := reconcileGate(g)
			Expect(stalled()).To(BeNil(), "a stall for attempt 1 must not be written once attempt 2 is current")
			Expect(res.RequeueAfter).To(BeNumerically(">", 0))
			Expect(res.RequeueAfter).To(BeNumerically("<=", 2*time.Second))
		})

		It("stamps a stall that is written with the check's error time, not the clock, so it is not after the retry's cutoff", func() {
			stale := staleKuberik()
			retryAt = errAt.Add(time.Second)
			history(2, kuberikrolloutv1alpha1.BakeStatusDeploying, time.Now().Add(-10*time.Minute), &retryAt)
			// The live read is as stale as the first one (the retry is written after it): the stall goes through.
			g := &RolloutStepGateReconciler{Client: stale, Scheme: k8sClient.Scheme(), Reader: stale}
			time.Sleep(1100 * time.Millisecond) // the clock is now a second past the error
			reconcileGate(g)
			st := stalled()
			Expect(st).NotTo(BeNil())
			Expect(st.Reason).To(Equal(stalledReasonBakeFailed))
			Expect(st.LastTransitionTime.Time.Equal(errAt)).To(BeTrue(), "stamped %v, the error was at %v", st.LastTransitionTime.Time, errAt)
			Expect(st.LastTransitionTime.Time.After(retryAt)).To(BeFalse(), "not after the retry's cutoff: the retried attempt does not fail on it")
		})
	})

	// A test of the current attempt that fails in the second its attempt began.
	Describe("a failure in the cutoff's second", func() {
		It("stamps a failed test of the current attempt after the attempt's cutoff", func() {
			cutoff := time.Now().Truncate(time.Second)
			history(2, kuberikrolloutv1alpha1.BakeStatusDeploying, cutoff.Add(-10*time.Minute), &cutoff)
			f.setTestFailed(ctx, cutoff, false) // its Failed condition is in the cutoff's second
			t := &rolloutv1alpha1.RolloutTest{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: f.ns, Name: f.rolloutTest.Name}, t)).To(Succeed())
			t.Status.ObservedAttempt = 2
			Expect(k8sClient.Status().Update(ctx, t)).To(Succeed())

			// The causal stamp, cutoff + 1s, is not yet reached: nothing is written until the clock gets there.
			res := reconcileGate(f.reconciler)
			if time.Now().Before(cutoff.Add(time.Second)) {
				Expect(stalled()).To(BeNil(), "never a transition time later than the clock")
				Expect(res.RequeueAfter).To(BeNumerically(">", 0))
				Expect(res.RequeueAfter).To(BeNumerically("<=", 1100*time.Millisecond))
			}
			time.Sleep(time.Until(cutoff.Add(time.Second)) + 50*time.Millisecond)
			reconcileGate(f.reconciler)
			st := stalled()
			Expect(st).NotTo(BeNil())
			Expect(st.Reason).To(Equal("RolloutTestFailed"))
			Expect(st.LastTransitionTime.Time.After(cutoff)).To(BeTrue(), "after the cutoff, or the Rollout waits for the 10 minute default")
			Expect(st.LastTransitionTime.Time).To(Equal(cutoff.Add(time.Second)))
			Expect(st.LastTransitionTime.Time.After(time.Now())).To(BeFalse(), "and not after the clock")
		})

		// N2, the 8-step trace: attempt 1's test fails in the attempt's first second; the gate
		// must not stamp the second after; the Rollout fails, the retry is written in that same
		// second; the retried attempt of a healthy app must not fail on the old stall.
		It("nothing from the future is written, so a retry in the same second is not failed by it", func() {
			cutoff := time.Now().Truncate(time.Second)
			history(1, kuberikrolloutv1alpha1.BakeStatusInProgress, cutoff, nil)
			f.setTestFailed(ctx, cutoff, false)
			t := &rolloutv1alpha1.RolloutTest{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: f.ns, Name: f.rolloutTest.Name}, t)).To(Succeed())
			t.Status.ObservedAttempt = 1
			Expect(k8sClient.Status().Update(ctx, t)).To(Succeed())
			reconcileGate(f.reconciler)
			if time.Now().Before(cutoff.Add(time.Second)) {
				Expect(stalled()).To(BeNil(), "the stamp would be a second ahead of the clock")
			}
			// The retry, in the same second: attempt 2, cutoff = the same second.
			history(2, kuberikrolloutv1alpha1.BakeStatusDeploying, cutoff, &cutoff)
			reconcileGate(f.reconciler)
			time.Sleep(1100 * time.Millisecond)
			reconcileGate(f.reconciler)
			if st := stalled(); st != nil {
				Expect(st.LastTransitionTime.Time.After(cutoff)).To(BeFalse(), "attempt 2 must not meet a witness after its cutoff")
			}
			// Whatever is on the object, it is not later than the clock.
			if st := stalled(); st != nil {
				Expect(st.LastTransitionTime.Time.After(time.Now())).To(BeFalse())
			}
		})

		// a second Rollout deploying through the shared check in that second takes its
		// cutoff at the clock: a transition time later than the clock would sit after it.
		It("a stall is never stamped later than the clock", func() {
			cutoff := time.Now().Truncate(time.Second)
			history(2, kuberikrolloutv1alpha1.BakeStatusDeploying, cutoff.Add(-10*time.Minute), &cutoff)
			f.setTestFailed(ctx, cutoff, false)
			t := &rolloutv1alpha1.RolloutTest{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: f.ns, Name: f.rolloutTest.Name}, t)).To(Succeed())
			t.Status.ObservedAttempt = 2
			Expect(k8sClient.Status().Update(ctx, t)).To(Succeed())
			for i := 0; i < 5; i++ {
				reconcileGate(f.reconciler)
				if st := stalled(); st != nil {
					Expect(st.LastTransitionTime.Time.After(time.Now())).To(BeFalse(), "at no instant a witness from the future")
					break
				}
				time.Sleep(300 * time.Millisecond)
			}
			Expect(stalled()).NotTo(BeNil(), "the failure is counted, at most about a second later")
		})

		It("stamps evidence at its own time when that is after the cutoff, and just after the cutoff otherwise", func() {
			c := time.Now().Truncate(time.Second)
			Expect(causalStall(c.Add(5*time.Second), c).Time).To(Equal(c.Add(5 * time.Second)))
			Expect(causalStall(c, c).Time).To(Equal(c.Add(time.Second)))
			Expect(causalStall(c.Add(-time.Minute), c).Time).To(Equal(c.Add(time.Second)))
			Expect(causalStall(time.Time{}, c).Time).To(Equal(c.Add(time.Second)))
		})

		It("never fails the current attempt for a test of the previous one", func() {
			cutoff := time.Now().Truncate(time.Second)
			history(2, kuberikrolloutv1alpha1.BakeStatusDeploying, cutoff.Add(-10*time.Minute), &cutoff)
			f.setTestFailed(ctx, cutoff.Add(-time.Minute), false)
			t := &rolloutv1alpha1.RolloutTest{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: f.ns, Name: f.rolloutTest.Name}, t)).To(Succeed())
			t.Status.ObservedAttempt = 1
			Expect(k8sClient.Status().Update(ctx, t)).To(Succeed())
			reconcileGate(f.reconciler)
			Expect(stalled()).To(BeNil())
		})
	})

	// The last step is Completed, the workload still rolling out.
	Describe("pods crash after the last step was let go", func() {
		It("keeps judging the step checks until Kruise reports the rollout Healthy", func() {
			history(1, kuberikrolloutv1alpha1.BakeStatusInProgress, time.Now().Add(-10*time.Minute), nil)
			hc := stepCheck()
			k := kruise()
			k.Status.Phase = kruiserolloutv1beta1.RolloutPhaseProgressing
			k.Status.CanaryStatus.CurrentStepState = kruiserolloutv1beta1.CanaryStepStateCompleted
			k.Status.CurrentStepState = kruiserolloutv1beta1.CanaryStepStateCompleted
			Expect(k8sClient.Status().Update(ctx, k)).To(Succeed())
			reconcileGate(f.reconciler)
			Expect(stalled()).To(BeNil())

			time.Sleep(1500 * time.Millisecond)
			failCheck(hc, time.Now())
			res := reconcileGate(f.reconciler)
			st := stalled()
			Expect(st).NotTo(BeNil(), "the last step is Completed, the rollout is not Healthy: a crash is still a failure")
			Expect(st.Reason).To(Equal(stalledReasonBakeFailed))
			_ = res

			// Once Kruise reports Healthy the canary is over and the stall is cleared.
			k = kruise()
			k.Status.Phase = kruiserolloutv1beta1.RolloutPhaseHealthy
			Expect(k8sClient.Status().Update(ctx, k)).To(Succeed())
			reconcileGate(f.reconciler)
			Expect(stalled()).To(BeNil())
		})

		It("keeps polling while the last step is Completed and the checks are fine", func() {
			history(1, kuberikrolloutv1alpha1.BakeStatusInProgress, time.Now().Add(-10*time.Minute), nil)
			stepCheck()
			k := kruise()
			k.Status.Phase = kruiserolloutv1beta1.RolloutPhaseProgressing
			k.Status.CanaryStatus.CurrentStepState = kruiserolloutv1beta1.CanaryStepStateCompleted
			Expect(k8sClient.Status().Update(ctx, k)).To(Succeed())
			res := reconcileGate(f.reconciler)
			Expect(res.RequeueAfter).To(Equal(stepCheckPoll))
		})
	})
})

var _ = Describe("the label remover and a pod that keeps its name", func() {
	ctx := context.Background()
	var f *retryFixture
	var pod *corev1.Pod

	BeforeEach(func() {
		f = newRetryFixture(ctx)
		replicas := int32(0)
		sel := map[string]string{"app": "api"}
		d := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: f.ns},
			Spec: appsv1.DeploymentSpec{Replicas: &replicas, Selector: &metav1.LabelSelector{MatchLabels: sel},
				Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: sel},
					Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "busybox"}}}}},
		}
		Expect(k8sClient.Create(ctx, d)).To(Succeed())
		yes := true
		rs := &appsv1.ReplicaSet{
			ObjectMeta: metav1.ObjectMeta{Name: "app-rs", Namespace: f.ns, OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "apps/v1", Kind: "Deployment", Name: "app", UID: d.UID, Controller: &yes}}},
			Spec: appsv1.ReplicaSetSpec{Replicas: &replicas, Selector: d.Spec.Selector, Template: d.Spec.Template},
		}
		Expect(k8sClient.Create(ctx, rs)).To(Succeed())
		pod = &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "p1", Namespace: f.ns, Labels: map[string]string{"app": "api", batchIDLabel: "1"},
				OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "app-rs", UID: rs.UID, Controller: &yes}}},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "busybox"}}},
		}
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
		kr := &kuberikrolloutv1alpha1.Rollout{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: f.ns, Name: f.kuberikRollout.Name}, kr)).To(Succeed())
		kr.Status.History = []kuberikrolloutv1alpha1.DeploymentHistoryEntry{{Version: kuberikrolloutv1alpha1.VersionInfo{Tag: "1.0.0"},
			Timestamp: metav1.Now(), BakeStatus: k8sptr.To(kuberikrolloutv1alpha1.BakeStatusInProgress), Attempt: 1}}
		Expect(k8sClient.Status().Update(ctx, kr)).To(Succeed())
		k := &kruiserolloutv1beta1.Rollout{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: f.ns, Name: f.kruiseRollout.Name}, k)).To(Succeed())
		k.Status.Phase = kruiserolloutv1beta1.RolloutPhaseHealthy
		k.Status.CanaryStatus = nil
		Expect(k8sClient.Status().Update(ctx, k)).To(Succeed())
	})
	AfterEach(func() { f.cleanup(ctx) })

	batchOf := func() string {
		var p corev1.Pod
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: f.ns, Name: "p1"}, &p)).To(Succeed())
		return p.Labels[batchIDLabel]
	}
	reconcileRemover := func(r *RolloutReconciler) error {
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: f.ns, Name: f.kruiseRollout.Name}})
		return err
	}

	It("re-reads the live Rollout before every pod's patch, not only the first", func() {
		p2 := pod.DeepCopy()
		p2.Name, p2.ResourceVersion, p2.UID = "p2", "", ""
		Expect(k8sClient.Create(ctx, p2)).To(Succeed())
		wc, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
		Expect(err).NotTo(HaveOccurred())
		// The first live read says idle, the second says a canary started in between.
		gets := 0
		live := interceptor.NewClient(wc, interceptor.Funcs{Get: func(ctx context.Context, cl client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := cl.Get(ctx, k, obj, opts...); err != nil {
				return err
			}
			if ro, ok := obj.(*kruiserolloutv1beta1.Rollout); ok {
				if gets++; gets > 1 {
					ro.Status.Phase = kruiserolloutv1beta1.RolloutPhaseProgressing
					ro.Status.CanaryStatus = &kruiserolloutv1beta1.CanaryStatus{CurrentStepState: "StepUpgrade"}
				}
			}
			return nil
		}})
		Expect(reconcileRemover(&RolloutReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Reader: live})).To(Succeed())
		var pods corev1.PodList
		Expect(k8sClient.List(ctx, &pods, client.InNamespace(f.ns))).To(Succeed())
		labelled := 0
		for _, p := range pods.Items {
			if _, ok := p.Labels[batchIDLabel]; ok {
				labelled++
			}
		}
		Expect(labelled).To(Equal(1), "the first pod was patched while the rollout was idle, the second one was not")
	})

	It("does not strip the label of a pod that was relabelled between the list and the patch", func() {
		wc, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
		Expect(err).NotTo(HaveOccurred())
		// Kruise's new canary relabels the same-named pod after the list, before our patch.
		c := interceptor.NewClient(wc, interceptor.Funcs{Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if _, ok := obj.(*corev1.Pod); ok {
				var p corev1.Pod
				Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), &p)).To(Succeed())
				p.Labels[batchIDLabel] = "2"
				Expect(k8sClient.Update(ctx, &p)).To(Succeed())
			}
			return cl.Patch(ctx, obj, patch, opts...)
		}})
		err = reconcileRemover(&RolloutReconciler{Client: c, Scheme: k8sClient.Scheme(), Reader: k8sClient})
		Expect(err).To(HaveOccurred(), "the patch was refused; the reconcile is retried")
		Expect(batchOf()).To(Equal("2"), "the new canary's label stays")
	})

	// the gate keeps judging the step checks until Kruise reports the rollout Healthy
	// (see "pods crash after the last step was let go"); the remover must not strip the label the step check selects by before that.
	It("a Completed last step is not idle: labels stay, the gate still stalls a crashing pod, and they go at Healthy", func() {
		k := &kruiserolloutv1beta1.Rollout{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: f.ns, Name: f.kruiseRollout.Name}, k)).To(Succeed())
		k.Status.Phase = kruiserolloutv1beta1.RolloutPhaseProgressing
		k.Status.CanaryStatus = &kruiserolloutv1beta1.CanaryStatus{CanaryRevision: testRev1, CurrentStepIndex: 1, CurrentStepState: kruiserolloutv1beta1.CanaryStepStateCompleted}
		k.Status.CurrentStepIndex, k.Status.CurrentStepState = 1, kruiserolloutv1beta1.CanaryStepStateCompleted
		Expect(k8sClient.Status().Update(ctx, k)).To(Succeed())
		Expect(canaryFinished(k)).To(BeFalse())

		// The remover leaves it alone, however often it looks.
		for i := 0; i < 3; i++ {
			Expect(reconcileRemover(&RolloutReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Reader: k8sClient})).To(Succeed())
			Expect(batchOf()).To(Equal("1"), "the step check selects by this label until the canary is over; removing and re-adding it would restart the bake")
		}

		// A pod of the batch crash-loops: the step check fails, the gate stalls.
		hc := &kuberikrolloutv1alpha1.HealthCheck{
			ObjectMeta: metav1.ObjectMeta{Name: "step-1", Namespace: f.ns, Labels: map[string]string{"app": gateLabel, kuberikrolloutv1alpha1.ResourceTargetKindLabel: "Pod", kuberikrolloutv1alpha1.ResourceTargetBatchLabel: "1"}},
			Spec: kuberikrolloutv1alpha1.HealthCheckSpec{Class: k8sptr.To("kstatus"),
				Bake: &kuberikrolloutv1alpha1.BakeSpec{Timeout: &metav1.Duration{Duration: time.Hour}}},
		}
		Expect(k8sClient.Create(ctx, hc)).To(Succeed())
		sel := &kuberikrolloutv1alpha1.Rollout{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: f.ns, Name: f.kuberikRollout.Name}, sel)).To(Succeed())
		sel.Spec.HealthCheckSelector = &kuberikrolloutv1alpha1.HealthCheckSelectorConfig{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": gateLabel}}}
		Expect(k8sClient.Update(ctx, sel)).To(Succeed())
		g := &RolloutStepGateReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Reader: k8sClient}
		key := types.NamespacedName{Namespace: f.ns, Name: f.kruiseRollout.Name}
		_, err := g.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		time.Sleep(1500 * time.Millisecond)
		now := metav1.Now()
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(hc), hc)).To(Succeed())
		hc.Status.Status = kuberikrolloutv1alpha1.HealthStatusUnhealthy
		hc.Status.LastErrorTime, hc.Status.LastChangeTime, hc.Status.LastEvaluatedTime = &now, &now, &now
		Expect(k8sClient.Status().Update(ctx, hc)).To(Succeed())
		_, err = g.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, k)).To(Succeed())
		var reason string
		for _, c := range k.Status.Conditions {
			if c.Type == kruiserolloutv1beta1.RolloutConditionType("Stalled") && c.Status == corev1.ConditionTrue {
				reason = c.Reason
			}
		}
		Expect(reason).To(Equal(stalledReasonBakeFailed))
		Expect(batchOf()).To(Equal("1"))

		// Kruise reports the rollout Healthy: now the labels go.
		Expect(k8sClient.Get(ctx, key, k)).To(Succeed())
		k.Status.Phase = kruiserolloutv1beta1.RolloutPhaseHealthy
		Expect(k8sClient.Status().Update(ctx, k)).To(Succeed())
		Expect(canaryFinished(k)).To(BeTrue())
		Expect(reconcileRemover(&RolloutReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Reader: k8sClient})).To(Succeed())
		Expect(batchOf()).To(BeEmpty())
	})

	It("still removes the label of an idle rollout", func() {
		Expect(reconcileRemover(&RolloutReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Reader: k8sClient})).To(Succeed())
		Expect(batchOf()).To(BeEmpty())
	})
})
