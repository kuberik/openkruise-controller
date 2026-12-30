package controller

// Wake-up coverage. The class of bug these catch is "a
// consumer reads a status that nothing makes it look at": the decision is right
// whenever it runs, but it does not run. Every spec here starts the real manager
// with the real controllers, makes ONE change the way the producing controller
// would, and never calls Reconcile itself. What it asserts is that the consumer
// reacts within a bound. A consumer that is woken by an event reacts within
// eventBound; one that is interval-driven by design is asserted against its own
// interval (named in the spec).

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
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	rolloutv1alpha1 "github.com/kuberik/openkruise-controller/api/v1alpha1"
	kuberikrolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
	kruiserolloutv1beta1 "github.com/openkruise/kruise-rollout-api/rollouts/v1beta1"
)

// eventBound is how long an event-driven reaction may take. The envtest API server is
// local, so a real reaction takes well under a second; the bound leaves room for a
// loaded machine and stays below every poll interval of the controllers, so that a
// missing watch is not hidden by a timer.
const eventBound = 3 * time.Second

// startWakeManager runs the controllers of this repo, as cmd/main.go builds them,
// against the namespace only: all three, or only the named ones ("test", "gate",
// "batchlabel") to show that a consumer is woken by its own watches and not by what
// another controller happens to write.
func startWakeManager(ns string, only ...string) {
	GinkgoHelper()
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:                 k8sClient.Scheme(),
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		Cache:                  cache.Options{DefaultNamespaces: map[string]cache.Config{ns: {}}},
		Controller:             config.Controller{SkipNameValidation: k8sptr.To(true)},
	})
	Expect(err).NotTo(HaveOccurred())
	want := func(name string) bool {
		if len(only) == 0 {
			return true
		}
		for _, o := range only {
			if o == name {
				return true
			}
		}
		return false
	}
	if want("test") {
		Expect((&RolloutTestReconciler{Client: mgr.GetClient(), Scheme: mgr.GetScheme()}).SetupWithManager(mgr)).To(Succeed())
	}
	if want("gate") {
		Expect((&RolloutStepGateReconciler{Client: mgr.GetClient(), Scheme: mgr.GetScheme(), Recorder: mgr.GetEventRecorderFor("rolloutstepgate")}).SetupWithManager(mgr)).To(Succeed()) //nolint:staticcheck // SA1019
	}
	if want("stepcheck") {
		Expect((&RolloutStepCheckReconciler{Client: mgr.GetClient(), Scheme: mgr.GetScheme(), Reader: mgr.GetAPIReader()}).SetupWithManager(mgr)).To(Succeed())
	}
	if want("batchlabel") {
		Expect((&RolloutReconciler{Client: mgr.GetClient(), Scheme: mgr.GetScheme(), Reader: mgr.GetAPIReader()}).SetupWithManager(mgr)).To(Succeed())
	}
	mctx, cancelMgr := context.WithCancel(context.Background())
	DeferCleanup(cancelMgr)
	go func() { defer GinkgoRecover(); _ = mgr.Start(mctx) }()
	Expect(mgr.GetCache().WaitForCacheSync(mctx)).To(BeTrue())
}

var _ = Describe("Wake-up coverage: the controllers react to a change with no manual Reconcile", func() {
	ctx := context.Background()
	var f *retryFixture

	BeforeEach(func() { f = newRetryFixture(ctx) })
	AfterEach(func() { f.cleanup(ctx) })

	kruise := func() *kruiserolloutv1beta1.Rollout {
		GinkgoHelper()
		var k kruiserolloutv1beta1.Rollout
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: f.ns, Name: f.kruiseRollout.Name}, &k)).To(Succeed())
		return &k
	}
	stalledReason := func() string {
		for _, c := range kruise().Status.Conditions {
			if c.Type == kruiserolloutv1beta1.RolloutConditionType("Stalled") && c.Status == corev1.ConditionTrue {
				return c.Reason
			}
		}
		return ""
	}
	// kuberikHistory makes the kuberik Rollout publish an attempt, as its controller does.
	kuberikHistory := func(attempt int64, bake string) {
		GinkgoHelper()
		kr := &kuberikrolloutv1alpha1.Rollout{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: f.ns, Name: f.kuberikRollout.Name}, kr)).To(Succeed())
		now := metav1.Now()
		kr.Status.History = []kuberikrolloutv1alpha1.DeploymentHistoryEntry{{
			Version: kuberikrolloutv1alpha1.VersionInfo{Tag: "1.0.0"}, Timestamp: metav1.NewTime(now.Add(-time.Minute)),
			BakeStatus: &bake, Attempt: attempt, DeployKind: kuberikrolloutv1alpha1.DeployKindAutomatic,
		}}
		Expect(k8sClient.Status().Update(ctx, kr)).To(Succeed())
	}
	setStep := func(state string) {
		GinkgoHelper()
		k := kruise()
		k.Status.Phase = kruiserolloutv1beta1.RolloutPhaseProgressing
		k.Status.CanaryStatus.CurrentStepState = kruiserolloutv1beta1.CanaryStepState(state)
		k.Status.CurrentStepState = kruiserolloutv1beta1.CanaryStepState(state)
		Expect(k8sClient.Status().Update(ctx, k)).To(Succeed())
	}
	stepCheck := func() *kuberikrolloutv1alpha1.HealthCheck {
		GinkgoHelper()
		hc := &kuberikrolloutv1alpha1.HealthCheck{
			ObjectMeta: metav1.ObjectMeta{Name: "step-1", Namespace: f.ns, Labels: map[string]string{"app": gateLabel, kuberikrolloutv1alpha1.ResourceTargetKindLabel: "Pod", kuberikrolloutv1alpha1.ResourceTargetBatchLabel: "1"}},
			Spec: kuberikrolloutv1alpha1.HealthCheckSpec{
				Class: k8sptr.To("kstatus"),
				Bake:  &kuberikrolloutv1alpha1.BakeSpec{Timeout: &metav1.Duration{Duration: time.Hour}},
			},
		}
		Expect(k8sClient.Create(ctx, hc)).To(Succeed())
		// the kuberik Rollout selects it (app=gateLabel): the pod checks it selects that name batch 1 gate step 1
		sel := &kuberikrolloutv1alpha1.Rollout{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: f.ns, Name: f.kuberikRollout.Name}, sel)).To(Succeed())
		sel.Spec.HealthCheckSelector = &kuberikrolloutv1alpha1.HealthCheckSelectorConfig{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": gateLabel}}}
		Expect(k8sClient.Update(ctx, sel)).To(Succeed())
		return hc
	}

	// Dependency: kuberik Rollout attempt bump (the retry annotation's effect) -> the
	// gate and the RolloutTest controller. The retry annotation itself is handled by the
	// kuberik Rollout controller (rollout-controller's wakeup_manager_test.go); what it
	// publishes is a new history[0].attempt, and that is what these two consumers read.
	It("a retry (attempt bump) clears the gate's stall and resets the RolloutTest, no event but the attempt", func() {
		// Attempt 1 failed on its test; the gate stalled the Kruise Rollout for it.
		kuberikHistory(1, kuberikrolloutv1alpha1.BakeStatusFailed)
		f.setTestFailed(ctx, time.Now().Add(-time.Minute), false)
		k := &rolloutv1alpha1.RolloutTest{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: f.ns, Name: f.rolloutTest.Name}, k)).To(Succeed())
		k.Status.ObservedAttempt = 1
		Expect(k8sClient.Status().Update(ctx, k)).To(Succeed())
		startWakeManager(f.ns)
		Eventually(stalledReason, 10*time.Second, 100*time.Millisecond).ShouldNot(BeEmpty(), "the gate stalls the failed attempt")
		Consistently(func() int64 {
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: f.ns, Name: f.rolloutTest.Name}, k)).To(Succeed())
			return k.Status.ObservedAttempt
		}, 2*time.Second, 200*time.Millisecond).Should(BeEquivalentTo(1), "settled: nothing is going to happen on its own")

		// The retry: the kuberik Rollout controller bumps the attempt and starts it again.
		kuberikHistory(2, kuberikrolloutv1alpha1.BakeStatusDeploying)

		Eventually(func() string { return stalledReason() }, eventBound, 100*time.Millisecond).Should(BeEmpty(), "the gate clears the stall of attempt 1")
		Eventually(func() int64 {
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: f.ns, Name: f.rolloutTest.Name}, k)).To(Succeed())
			return k.Status.ObservedAttempt
		}, eventBound, 100*time.Millisecond).Should(BeEquivalentTo(2), "the RolloutTest runs again for attempt 2")
		Expect(k.Status.Phase).NotTo(Equal(rolloutv1alpha1.RolloutTestPhaseFailed), "reset, not left failed")
	})

	// The same, when nothing is stalled and so the gate has nothing to write that the
	// RolloutTest controller watches: the test passed for attempt 1 and the retry
	// asks for attempt 2.
	It("a retry resets a RolloutTest that was not part of a stall", func() {
		kuberikHistory(1, kuberikrolloutv1alpha1.BakeStatusSucceeded)
		k := &rolloutv1alpha1.RolloutTest{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: f.ns, Name: f.rolloutTest.Name}, k)).To(Succeed())
		k.Status.Phase = rolloutv1alpha1.RolloutTestPhaseSucceeded
		k.Status.ObservedAttempt = 1
		Expect(k8sClient.Status().Update(ctx, k)).To(Succeed())
		startWakeManager(f.ns)
		Consistently(func() int64 {
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: f.ns, Name: f.rolloutTest.Name}, k)).To(Succeed())
			return k.Status.ObservedAttempt
		}, 3*time.Second, 200*time.Millisecond).Should(BeEquivalentTo(1))

		kuberikHistory(2, kuberikrolloutv1alpha1.BakeStatusDeploying)

		Eventually(func() int64 {
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: f.ns, Name: f.rolloutTest.Name}, k)).To(Succeed())
			return k.Status.ObservedAttempt
		}, eventBound, 100*time.Millisecond).Should(BeEquivalentTo(2))
		Expect(k.Status.Phase).NotTo(Equal(rolloutv1alpha1.RolloutTestPhaseSucceeded), "reset, not left as attempt 1 found it")
	})

	// The RolloutTest controller on its own: it reads history[0].attempt of the kuberik
	// Rollout; does anything wake it when only that changes?
	It("the RolloutTest controller alone hears an attempt bump of the kuberik Rollout", func() {
		kuberikHistory(1, kuberikrolloutv1alpha1.BakeStatusSucceeded)
		k := &rolloutv1alpha1.RolloutTest{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: f.ns, Name: f.rolloutTest.Name}, k)).To(Succeed())
		k.Status.Phase = rolloutv1alpha1.RolloutTestPhaseSucceeded
		k.Status.ObservedAttempt = 1
		Expect(k8sClient.Status().Update(ctx, k)).To(Succeed())
		startWakeManager(f.ns, "test")
		Consistently(func() int64 {
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: f.ns, Name: f.rolloutTest.Name}, k)).To(Succeed())
			return k.Status.ObservedAttempt
		}, 3*time.Second, 200*time.Millisecond).Should(BeEquivalentTo(1))

		kuberikHistory(2, kuberikrolloutv1alpha1.BakeStatusDeploying)

		Eventually(func() int64 {
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: f.ns, Name: f.rolloutTest.Name}, k)).To(Succeed())
			return k.Status.ObservedAttempt
		}, eventBound, 100*time.Millisecond).Should(BeEquivalentTo(2))
	})

	// Dependency: the kuberik Rollout failing its bake -> the gate (RolloutFailed stall).
	It("the kuberik Rollout failing the attempt stalls the step", func() {
		kuberikHistory(1, kuberikrolloutv1alpha1.BakeStatusInProgress)
		setStep("StepUpgrade")
		startWakeManager(f.ns, "gate")
		Consistently(stalledReason, 2*time.Second, 200*time.Millisecond).Should(BeEmpty())
		kuberikHistory(1, kuberikrolloutv1alpha1.BakeStatusFailed)
		Eventually(stalledReason, eventBound, 100*time.Millisecond).Should(Equal("RolloutFailed"))
	})

	// Dependency: a RolloutTest finishing -> the gate (event: the gate watches RolloutTests).
	It("a RolloutTest that fails stalls the step", func() {
		kuberikHistory(1, kuberikrolloutv1alpha1.BakeStatusInProgress)
		k := &rolloutv1alpha1.RolloutTest{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: f.ns, Name: f.rolloutTest.Name}, k)).To(Succeed())
		k.Status.ObservedAttempt = 1
		k.Status.Phase = rolloutv1alpha1.RolloutTestPhaseRunning
		Expect(k8sClient.Status().Update(ctx, k)).To(Succeed())
		startWakeManager(f.ns, "gate")
		Consistently(stalledReason, 2*time.Second, 200*time.Millisecond).Should(BeEmpty())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: f.ns, Name: f.rolloutTest.Name}, k)).To(Succeed())
		k.Status.Phase = rolloutv1alpha1.RolloutTestPhaseFailed
		Expect(k8sClient.Status().Update(ctx, k)).To(Succeed())
		Eventually(stalledReason, eventBound, 100*time.Millisecond).Should(Equal("RolloutTestFailed"))
	})

	// Dependency: a step check changing -> the gate. INTERVAL-DRIVEN by design: the gate
	// watches a check's labels only ("its status writes are not looked at"); it looks at
	// a running canary every stepCheckPoll (10 s) and at a paused step every 5 s at most.
	It("a step check turning Unhealthy stalls a running canary within stepCheckPoll", func() {
		kuberikHistory(1, kuberikrolloutv1alpha1.BakeStatusInProgress)
		hc := stepCheck()
		setStep("StepUpgrade") // scaling up, not paused
		startWakeManager(f.ns)
		Consistently(stalledReason, 3*time.Second, 200*time.Millisecond).Should(BeEmpty())

		errAt := metav1.Now()
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: f.ns, Name: hc.Name}, hc)).To(Succeed())
		hc.Status.Status = kuberikrolloutv1alpha1.HealthStatusUnhealthy
		hc.Status.LastErrorTime, hc.Status.LastChangeTime, hc.Status.LastEvaluatedTime = &errAt, &errAt, &errAt
		Expect(k8sClient.Status().Update(ctx, hc)).To(Succeed())
		wrote := time.Now()

		Eventually(stalledReason, stepCheckPoll+eventBound, 100*time.Millisecond).Should(Equal(stalledReasonBakeFailed))
		GinkgoWriter.Printf("step check Unhealthy -> Stalled after %v (stepCheckPoll %v)\n", time.Since(wrote), stepCheckPoll)
	})

	It("a step check that bakes lets a paused step continue within 5 s", func() {
		kuberikHistory(1, kuberikrolloutv1alpha1.BakeStatusInProgress)
		hc := stepCheck()
		setStep(testStepPaused)
		// A test of the step that already passed, so only the check holds the step.
		k := &rolloutv1alpha1.RolloutTest{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: f.ns, Name: f.rolloutTest.Name}, k)).To(Succeed())
		k.Status.Phase, k.Status.ObservedAttempt = rolloutv1alpha1.RolloutTestPhaseSucceeded, 1
		Expect(k8sClient.Status().Update(ctx, k)).To(Succeed())
		startWakeManager(f.ns)
		paused := func() bool {
			c := kruise().Spec.Strategy.Canary
			return c != nil && c.Steps[0].Pause.Duration != nil && *c.Steps[0].Pause.Duration > 0
		}
		Consistently(paused, 3*time.Second, 200*time.Millisecond).Should(BeTrue(), "the check has not been read: the step waits")

		at := metav1.Now()
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: f.ns, Name: hc.Name}, hc)).To(Succeed())
		hc.Status.Status = kuberikrolloutv1alpha1.HealthStatusHealthy
		hc.Status.HealthySince, hc.Status.LastChangeTime, hc.Status.LastEvaluatedTime = &at, &at, &at
		Expect(k8sClient.Status().Update(ctx, hc)).To(Succeed())

		Eventually(paused, 5*time.Second+eventBound, 100*time.Millisecond).Should(BeFalse())
	})

	// Dependency: canary completion -> the batch label remover (event: it is a controller
	// For the Kruise Rollout).
	Describe("the batch label remover", func() {
		var pod func(name string) string
		BeforeEach(func() {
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
			Expect(k8sClient.Create(ctx, &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "p1", Namespace: f.ns, Labels: map[string]string{"app": "api", batchIDLabel: "1"},
					OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "app-rs", UID: rs.UID, Controller: &yes}}},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "busybox"}}},
			})).To(Succeed())
			pod = func(name string) string {
				var p corev1.Pod
				Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: f.ns, Name: name}, &p)).To(Succeed())
				return p.Labels[batchIDLabel]
			}
		})

		It("a canary finishing removes the label, a canary in progress keeps it", func() {
			// The kuberik Rollout must manage the Kruise Rollout for the remover to act.
			kuberikHistory(1, kuberikrolloutv1alpha1.BakeStatusInProgress)
			setStep(testStepPaused)
			startWakeManager(f.ns)
			Consistently(func() string { return pod("p1") }, 3*time.Second, 200*time.Millisecond).Should(Equal("1"), "a canary is in progress: Kruise would put it back")

			k := kruise()
			k.Status.Phase = kruiserolloutv1beta1.RolloutPhaseHealthy
			k.Status.CanaryStatus.CurrentStepState = kruiserolloutv1beta1.CanaryStepStateCompleted
			Expect(k8sClient.Status().Update(ctx, k)).To(Succeed())

			Eventually(func() string { return pod("p1") }, eventBound, 100*time.Millisecond).Should(BeEmpty())
		})
	})
})
