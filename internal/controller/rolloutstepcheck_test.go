package controller

// RolloutStepCheck: generation, the gate, deletion, wake-ups.

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	k8sptr "k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	rolloutv1alpha1 "github.com/kuberik/openkruise-controller/api/v1alpha1"
	kuberikrolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
	kruiserolloutv1beta1 "github.com/openkruise/kruise-rollout-api/rollouts/v1beta1"
)

var _ = Describe("RolloutStepCheck", func() {
	ctx := context.Background()
	var f *retryFixture
	var rec *RolloutStepCheckReconciler

	BeforeEach(func() {
		f = newRetryFixture(ctx)
		rec = &RolloutStepCheckReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Reader: k8sClient}
	})
	AfterEach(func() { f.cleanup(ctx) })

	key := func(name string) types.NamespacedName { return types.NamespacedName{Namespace: f.ns, Name: name} }
	deployment := func(sel map[string]string) {
		GinkgoHelper()
		replicas := int32(0)
		Expect(k8sClient.Create(ctx, &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: f.ns},
			Spec: appsv1.DeploymentSpec{Replicas: &replicas, Selector: &metav1.LabelSelector{MatchLabels: sel},
				Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: sel},
					Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "busybox"}}}}},
		})).To(Succeed())
	}
	newRSC := func(name string, step int32, lbl map[string]string, ann map[string]string) *rolloutv1alpha1.RolloutStepCheck {
		GinkgoHelper()
		c := &rolloutv1alpha1.RolloutStepCheck{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: f.ns, Labels: lbl, Annotations: ann},
			Spec: rolloutv1alpha1.RolloutStepCheckSpec{RolloutName: f.kruiseRollout.Name, StepIndex: step,
				Bake: &kuberikrolloutv1alpha1.BakeSpec{Time: &metav1.Duration{Duration: 5 * time.Minute}, Timeout: &metav1.Duration{Duration: 10 * time.Minute}}},
		}
		Expect(k8sClient.Create(ctx, c)).To(Succeed())
		return c
	}
	reconcileRSC := func(name string) *rolloutv1alpha1.RolloutStepCheck {
		GinkgoHelper()
		_, err := rec.Reconcile(ctx, reconcile.Request{NamespacedName: key(name)})
		Expect(err).NotTo(HaveOccurred())
		c := &rolloutv1alpha1.RolloutStepCheck{}
		Expect(k8sClient.Get(ctx, key(name), c)).To(Succeed())
		return c
	}
	ready := func(c *rolloutv1alpha1.RolloutStepCheck) *metav1.Condition {
		return meta.FindStatusCondition(c.Status.Conditions, rolloutv1alpha1.StepCheckReady)
	}

	Describe("generation", func() {
		It("derives the pod selector of a Deployment workload, adds the batch label, copies bake, owns it, and copies labels and annotations like every producer", func() {
			deployment(map[string]string{"app": "api"})
			newRSC("api-step-1", 1, map[string]string{"app": "api", "env": "prod"},
				map[string]string{"kuberik.com/severity": "Warning", "healthcheck.kuberik.com/requeue-interval": "5s",
					"kubectl.kubernetes.io/last-applied-configuration": "{}", "kustomize.toolkit.fluxcd.io/checksum": "x", "owner": "me"})
			c := reconcileRSC("api-step-1")
			Expect(ready(c).Status).To(Equal(metav1.ConditionTrue))
			Expect(c.Status.HealthCheckName).To(Equal("api-step-1"))

			rhc := &kuberikrolloutv1alpha1.ResourceHealthCheck{}
			Expect(k8sClient.Get(ctx, key("api-step-1"), rhc)).To(Succeed())
			Expect(rhc.Spec.Target.Kind).To(Equal("Pod"))
			Expect(rhc.Spec.Target.Selector.MatchLabels).To(Equal(map[string]string{"app": "api", kuberikrolloutv1alpha1.KruiseBatchIDLabel: "1"}))
			Expect(rhc.Spec.Bake.Time.Duration).To(Equal(5 * time.Minute))
			Expect(rhc.Spec.Bake.Timeout.Duration).To(Equal(10 * time.Minute))
			Expect(metav1.IsControlledBy(rhc, c)).To(BeTrue())
			Expect(rhc.Labels).To(Equal(map[string]string{"app": "api", "env": "prod",
				rolloutv1alpha1.StepCheckLabel: "api-step-1", rolloutv1alpha1.StepCheckRolloutLabel: f.kruiseRollout.Name, rolloutv1alpha1.StepCheckIndexLabel: "1"}),
				"the producer's labels and the controller's three")
			Expect(rhc.Annotations).To(Equal(map[string]string{"kuberik.com/severity": "Warning", "healthcheck.kuberik.com/requeue-interval": "5s", "owner": "me"}),
				"no kubectl or flux bookkeeping")

			// A kuberik Rollout that selects app: api selects the step check too, on purpose: with
			// no canary pods it observes nothing and is not applicable (rollout-controller's
			// empty_selection_test.go: a first deploy and a rollback do not wait on it).
			sel := labels.SelectorFromSet(map[string]string{"app": "api"})
			Expect(sel.Matches(labels.Set(rhc.Labels))).To(BeTrue())

			// A user label cannot take the controller's marker.
			Expect(k8sClient.Get(ctx, key("api-step-1"), c)).To(Succeed())
			c.Labels[rolloutv1alpha1.StepCheckRolloutLabel] = "something-else"
			Expect(k8sClient.Update(ctx, c)).To(Succeed())
			reconcileRSC("api-step-1")
			Expect(k8sClient.Get(ctx, key("api-step-1"), rhc)).To(Succeed())
			Expect(rhc.Labels[rolloutv1alpha1.StepCheckRolloutLabel]).To(Equal(f.kruiseRollout.Name))
		})

		It("derives the selector of a StatefulSet workloadRef too (a CloneSet takes the same path: spec.selector)", func() {
			replicas := int32(0)
			Expect(k8sClient.Create(ctx, &appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{Name: "db", Namespace: f.ns},
				Spec: appsv1.StatefulSetSpec{Replicas: &replicas, ServiceName: "db",
					Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "db"}, MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "tier", Operator: metav1.LabelSelectorOpIn, Values: []string{"a"}}}},
					Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "db", "tier": "a"}},
						Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "busybox"}}}}},
			})).To(Succeed())
			k := &kruiserolloutv1beta1.Rollout{}
			Expect(k8sClient.Get(ctx, key(f.kruiseRollout.Name), k)).To(Succeed())
			k.Spec.WorkloadRef = kruiserolloutv1beta1.ObjectRef{APIVersion: "apps/v1", Kind: "StatefulSet", Name: "db"}
			Expect(k8sClient.Update(ctx, k)).To(Succeed())
			newRSC("db-step-1", 1, nil, nil)
			reconcileRSC("db-step-1")
			rhc := &kuberikrolloutv1alpha1.ResourceHealthCheck{}
			Expect(k8sClient.Get(ctx, key("db-step-1"), rhc)).To(Succeed())
			Expect(rhc.Spec.Target.Selector.MatchLabels).To(HaveKeyWithValue("app", "db"))
			Expect(rhc.Spec.Target.Selector.MatchLabels).To(HaveKeyWithValue(kuberikrolloutv1alpha1.KruiseBatchIDLabel, "1"))
			Expect(rhc.Spec.Target.Selector.MatchExpressions).To(HaveLen(1))
		})

		It("reports RolloutNotFound, StepOutOfRange, WorkloadSelectorUnknown and NameConflict, and generates nothing for them", func() {
			// workload missing
			newRSC("a", 1, nil, nil)
			c := reconcileRSC("a")
			Expect(ready(c).Reason).To(Equal(rolloutv1alpha1.ReasonWorkloadSelectorUnknown))
			Expect(ready(c).Status).To(Equal(metav1.ConditionFalse))
			Expect(k8sClient.Get(ctx, key("a"), &kuberikrolloutv1alpha1.ResourceHealthCheck{})).NotTo(Succeed())

			deployment(map[string]string{"app": "api"})
			newRSC("b", 7, nil, nil) // the fixture's Kruise Rollout has one step
			Expect(ready(reconcileRSC("b")).Reason).To(Equal(rolloutv1alpha1.ReasonStepOutOfRange))

			other := &rolloutv1alpha1.RolloutStepCheck{ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: f.ns},
				Spec: rolloutv1alpha1.RolloutStepCheckSpec{RolloutName: "nope", StepIndex: 1}}
			Expect(k8sClient.Create(ctx, other)).To(Succeed())
			Expect(ready(reconcileRSC("c")).Reason).To(Equal(rolloutv1alpha1.ReasonRolloutNotFound))

			Expect(k8sClient.Create(ctx, &kuberikrolloutv1alpha1.ResourceHealthCheck{
				ObjectMeta: metav1.ObjectMeta{Name: "d", Namespace: f.ns},
				Spec:       kuberikrolloutv1alpha1.ResourceHealthCheckSpec{Target: kuberikrolloutv1alpha1.ResourceTarget{Kind: "Pod", Name: "x"}},
			})).To(Succeed())
			newRSC("d", 1, nil, nil)
			Expect(ready(reconcileRSC("d")).Reason).To(Equal(rolloutv1alpha1.ReasonNameConflict))
		})

		It("a deleted RolloutStepCheck takes what it generated with it", func() {
			deployment(map[string]string{"app": "api"})
			c := newRSC("gone", 1, nil, nil)
			reconcileRSC("gone")
			Expect(k8sClient.Get(ctx, key("gone"), &kuberikrolloutv1alpha1.ResourceHealthCheck{})).To(Succeed())
			Expect(k8sClient.Delete(ctx, c)).To(Succeed())
			_, err := rec.Reconcile(ctx, reconcile.Request{NamespacedName: key("gone")})
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, key("gone"), &kuberikrolloutv1alpha1.ResourceHealthCheck{})).NotTo(Succeed())
		})
	})

	// generatedCheck is what rollout-controller's ResourceHealthCheck generator makes of the
	// ResourceHealthCheck (no controller of it runs in this suite).
	generatedCheck := func(name string) *kuberikrolloutv1alpha1.HealthCheck {
		GinkgoHelper()
		rhc := &kuberikrolloutv1alpha1.ResourceHealthCheck{}
		Expect(k8sClient.Get(ctx, key(name), rhc)).To(Succeed())
		lbl := map[string]string{}
		for k, v := range rhc.Labels {
			lbl[k] = v
		}
		lbl[kuberikrolloutv1alpha1.ResourceTargetKindLabel] = "Pod"
		lbl[kuberikrolloutv1alpha1.ResourceTargetBatchLabel] = rhc.Spec.Target.Selector.MatchLabels[kuberikrolloutv1alpha1.KruiseBatchIDLabel]
		hc := &kuberikrolloutv1alpha1.HealthCheck{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: f.ns, Labels: lbl},
			Spec: kuberikrolloutv1alpha1.HealthCheckSpec{Class: k8sptr.To("kstatus"), Bake: rhc.Spec.Bake,
				SourceRef: &kuberikrolloutv1alpha1.HealthCheckSourceRef{APIVersion: "kuberik.com/v1alpha1", Kind: "ResourceHealthCheck", Name: name}},
		}
		Expect(k8sClient.Create(ctx, hc)).To(Succeed())
		return hc
	}
	history := func() {
		GinkgoHelper()
		kr := &kuberikrolloutv1alpha1.Rollout{}
		Expect(k8sClient.Get(ctx, key(f.kuberikRollout.Name), kr)).To(Succeed())
		kr.Status.History = []kuberikrolloutv1alpha1.DeploymentHistoryEntry{{Version: kuberikrolloutv1alpha1.VersionInfo{Tag: "1.0.0"},
			Timestamp: metav1.NewTime(time.Now().Add(-10 * time.Minute)), BakeStatus: k8sptr.To(kuberikrolloutv1alpha1.BakeStatusInProgress), Attempt: 1}}
		Expect(k8sClient.Status().Update(ctx, kr)).To(Succeed())
	}
	stalled := func() *kruiserolloutv1beta1.RolloutCondition {
		k := &kruiserolloutv1beta1.Rollout{}
		Expect(k8sClient.Get(ctx, key(f.kruiseRollout.Name), k)).To(Succeed())
		for _, c := range k.Status.Conditions {
			if c.Type == kruiserolloutv1beta1.RolloutConditionType("Stalled") && c.Status == corev1.ConditionTrue {
				c := c
				return &c
			}
		}
		return nil
	}
	gate := func() *RolloutStepGateReconciler {
		return &RolloutStepGateReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Reader: k8sClient}
	}
	runGate := func() {
		GinkgoHelper()
		_, err := gate().Reconcile(ctx, reconcile.Request{NamespacedName: key(f.kruiseRollout.Name)})
		Expect(err).NotTo(HaveOccurred())
	}
	paused := func() bool {
		k := &kruiserolloutv1beta1.Rollout{}
		Expect(k8sClient.Get(ctx, key(f.kruiseRollout.Name), k)).To(Succeed())
		return k.Spec.Strategy.Canary.Steps[0].Pause.Duration != nil && *k.Spec.Strategy.Canary.Steps[0].Pause.Duration > 0
	}
	setStatus := func(name string, mut func(*kuberikrolloutv1alpha1.HealthCheckStatus, metav1.Time)) {
		GinkgoHelper()
		hc := &kuberikrolloutv1alpha1.HealthCheck{}
		Expect(k8sClient.Get(ctx, key(name), hc)).To(Succeed())
		mut(&hc.Status, metav1.Now())
		Expect(k8sClient.Status().Update(ctx, hc)).To(Succeed())
	}
	passedTest := func() {
		GinkgoHelper()
		t := &rolloutv1alpha1.RolloutTest{}
		Expect(k8sClient.Get(ctx, key(f.rolloutTest.Name), t)).To(Succeed())
		t.Status.Phase, t.Status.ObservedAttempt = rolloutv1alpha1.RolloutTestPhaseSucceeded, 1
		Expect(k8sClient.Status().Update(ctx, t)).To(Succeed())
	}

	Describe("the step gate", func() {
		BeforeEach(func() {
			deployment(map[string]string{"app": "api"})
			history()
			passedTest()
		})

		It("gates a step on a generated check with no annotation at all: held until it has baked, then the step continues", func() {
			c := newRSC("api-step-1", 1, nil, nil)
			c.Spec.Bake = nil // baked at the first fresh Healthy reading
			Expect(k8sClient.Update(ctx, c)).To(Succeed())
			reconcileRSC("api-step-1")
			generatedCheck("api-step-1")
			runGate()
			Expect(paused()).To(BeTrue(), "the check has not read anything yet")

			time.Sleep(1200 * time.Millisecond)
			setStatus("api-step-1", func(st *kuberikrolloutv1alpha1.HealthCheckStatus, now metav1.Time) {
				st.Status, st.HealthySince, st.LastChangeTime, st.LastEvaluatedTime = kuberikrolloutv1alpha1.HealthStatusHealthy, &now, &now, &now
			})
			runGate()
			Expect(paused()).To(BeFalse(), "baked: the step continues")
			Expect(stalled()).To(BeNil())
		})

		// A check writes only on a real change, so a steady Healthy from before the step carries an
		// old lastEvaluatedTime and the gate has no request to make it re-read. The step's pods are
		// selected by the batch label alone (no revision), so what keeps a Healthy of an earlier step or
		// deployment out is the gate's cutoff: only a reading written after the step began counts.
		It("does not count a Healthy written before the step began (a steady check from an earlier step or deployment)", func() {
			c := newRSC("api-step-1", 1, nil, nil)
			c.Spec.Bake = nil
			Expect(k8sClient.Update(ctx, c)).To(Succeed())
			reconcileRSC("api-step-1")
			generatedCheck("api-step-1")
			setStatus("api-step-1", func(st *kuberikrolloutv1alpha1.HealthCheckStatus, now metav1.Time) {
				old := metav1.NewTime(now.Add(-time.Hour))
				st.Status, st.HealthySince, st.LastChangeTime, st.LastEvaluatedTime = kuberikrolloutv1alpha1.HealthStatusHealthy, &old, &old, &old
			})
			runGate()
			runGate()
			Expect(paused()).To(BeTrue(), "a Healthy from before the step began does not release it")
			Expect(stalled()).To(BeNil())
			time.Sleep(1200 * time.Millisecond)
			setStatus("api-step-1", func(st *kuberikrolloutv1alpha1.HealthCheckStatus, now metav1.Time) {
				st.LastChangeTime, st.LastEvaluatedTime = &now, &now
			})
			runGate()
			Expect(paused()).To(BeFalse(), "a reading written after the step began counts")
		})

		// On a retry the generic reconciler resets the step check and the provider answers in
		// the same second as (or before) the gate's new step start; nothing writes the check again, so
		// lastEvaluatedTime > step start never turns true. The check's entry for the try the gate read is the other branch.
		It("counts a steady Healthy step check whose entry is the try the gate read, with no newer lastEvaluatedTime; not one with the old entry", func() {
			c := newRSC("api-step-1", 1, nil, nil)
			c.Spec.Bake = nil
			Expect(k8sClient.Update(ctx, c)).To(Succeed())
			reconcileRSC("api-step-1")
			generatedCheck("api-step-1")
			entry := func(attempt int64) []kuberikrolloutv1alpha1.ObservedRollout {
				return []kuberikrolloutv1alpha1.ObservedRollout{{Namespace: f.ns, Name: f.kuberikRollout.Name, DeploymentID: 0, Attempt: attempt}}
			}
			answered := func(attempt int64) {
				setStatus("api-step-1", func(st *kuberikrolloutv1alpha1.HealthCheckStatus, now metav1.Time) {
					old := metav1.NewTime(now.Add(-time.Hour)) // answered before the step start: time says stale
					st.Status, st.HealthySince, st.LastChangeTime, st.LastEvaluatedTime = kuberikrolloutv1alpha1.HealthStatusHealthy, &old, &old, &old
					st.ObservedRollouts = entry(attempt)
				})
			}
			answered(0) // an entry of another try (before the retry)
			runGate()
			runGate()
			Expect(paused()).To(BeTrue(), "a Healthy of an older try is not counted")
			answered(1) // reset for the gate's try, answered with no newer write
			runGate()
			Expect(paused()).To(BeFalse(), "the entry equals the try the gate read: fresh")
		})

		It("a check with a 5 minute bake holds the step while it has been healthy for less", func() {
			newRSC("api-step-1", 1, nil, nil)
			reconcileRSC("api-step-1")
			generatedCheck("api-step-1")
			runGate()
			time.Sleep(1200 * time.Millisecond)
			setStatus("api-step-1", func(st *kuberikrolloutv1alpha1.HealthCheckStatus, now metav1.Time) {
				st.Status, st.HealthySince, st.LastChangeTime, st.LastEvaluatedTime = kuberikrolloutv1alpha1.HealthStatusHealthy, &now, &now, &now
			})
			runGate()
			Expect(paused()).To(BeTrue())
			Expect(stalled()).To(BeNil())
		})

		It("a failing generated check stalls the step (BakeCheckFailed) naming the check", func() {
			newRSC("api-step-1", 1, nil, nil)
			reconcileRSC("api-step-1")
			generatedCheck("api-step-1")
			runGate() // records the step's start
			time.Sleep(1500 * time.Millisecond)
			setStatus("api-step-1", func(st *kuberikrolloutv1alpha1.HealthCheckStatus, now metav1.Time) {
				st.Status, st.LastErrorTime, st.LastChangeTime, st.LastEvaluatedTime = kuberikrolloutv1alpha1.HealthStatusUnhealthy, &now, &now, &now
			})
			runGate()
			time.Sleep(1200 * time.Millisecond)
			runGate()
			st := stalled()
			Expect(st).NotTo(BeNil())
			Expect(st.Reason).To(Equal(stalledReasonBakeFailed))
			Expect(st.Message).To(ContainSubstring("api-step-1"))
		})

		It("merges both sources: a selected hand-written batch check and a RolloutStepCheck both gate (the union), and nothing else does", func() {
			newRSC("api-step-1", 1, nil, nil)
			reconcileRSC("api-step-1")
			generatedCheck("api-step-1")
			podCheck := func(name string, lbl map[string]string) {
				GinkgoHelper()
				Expect(k8sClient.Create(ctx, &kuberikrolloutv1alpha1.HealthCheck{
					ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: f.ns, Labels: lbl},
					Spec:       kuberikrolloutv1alpha1.HealthCheckSpec{Class: k8sptr.To("kstatus")},
				})).To(Succeed())
			}
			// selected by the kuberik Rollout (app=gate-test), a pod check naming batch 1
			podCheck("custom", map[string]string{"app": gateLabel, kuberikrolloutv1alpha1.ResourceTargetKindLabel: "Pod", kuberikrolloutv1alpha1.ResourceTargetBatchLabel: "1"})
			// selected, batch 2: another step's
			podCheck("custom-2", map[string]string{"app": gateLabel, kuberikrolloutv1alpha1.ResourceTargetKindLabel: "Pod", kuberikrolloutv1alpha1.ResourceTargetBatchLabel: "2"})
			// selected, no batch: gates no step
			podCheck("custom-plain", map[string]string{"app": gateLabel, kuberikrolloutv1alpha1.ResourceTargetKindLabel: "Pod"})
			// names batch 1 but the Rollout does not select it
			podCheck("unselected", map[string]string{"scope": "step", kuberikrolloutv1alpha1.ResourceTargetKindLabel: "Pod", kuberikrolloutv1alpha1.ResourceTargetBatchLabel: "1"})
			kr := f.kuberik(ctx)
			kr.Spec.HealthCheckSelector = &kuberikrolloutv1alpha1.HealthCheckSelectorConfig{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": gateLabel}}}
			Expect(k8sClient.Update(ctx, kr)).To(Succeed())
			k := &kruiserolloutv1beta1.Rollout{}
			Expect(k8sClient.Get(ctx, key(f.kruiseRollout.Name), k)).To(Succeed())
			g := gate()
			got, invalid, err := g.gatingChecks(ctx, k, f.kuberik(ctx), 1)
			Expect(err).NotTo(HaveOccurred())
			Expect(invalid).To(BeEmpty())
			names := make([]string, 0, len(got))
			for _, c := range got {
				names = append(names, c.Name)
			}
			Expect(names).To(ConsistOf("api-step-1", "custom"))
		})

		It("a step check that cannot be generated stalls the step with its reason, never passes it", func() {
			newRSC("api-step-9", 9, nil, nil) // the Kruise Rollout has one step
			reconcileRSC("api-step-9")
			runGate()
			st := stalled()
			Expect(st).NotTo(BeNil())
			Expect(st.Reason).To(Equal(stalledReasonStepCheckUnavailable))
			Expect(st.Message).To(ContainSubstring(rolloutv1alpha1.ReasonStepOutOfRange))
			Expect(paused()).To(BeTrue())
		})

		It("a step check whose HealthCheck is not generated yet holds the step", func() {
			newRSC("api-step-1", 1, nil, nil)
			reconcileRSC("api-step-1") // the ResourceHealthCheck exists; rollout-controller has not made the HealthCheck
			runGate()
			st := stalled()
			Expect(st).NotTo(BeNil())
			Expect(st.Reason).To(Equal(stalledReasonStepCheckUnavailable))
			Expect(paused()).To(BeTrue())
		})

	})

	// Wake-ups, the real manager, no Reconcile of ours.
	Describe("wake-ups", func() {
		It("a RolloutStepCheck is generated within seconds, and a failing generated check stalls the step by the gate's own wake-ups", func() {
			deployment(map[string]string{"app": "api"})
			history()
			passedTest()
			startWakeManager(f.ns, "gate", "stepcheck")
			newRSC("api-step-1", 1, nil, nil)
			Eventually(func() error {
				return k8sClient.Get(ctx, key("api-step-1"), &kuberikrolloutv1alpha1.ResourceHealthCheck{})
			}, eventBound, 100*time.Millisecond).Should(Succeed(), "the ResourceHealthCheck appears with no Reconcile of ours")
			Eventually(func() metav1.ConditionStatus {
				c := &rolloutv1alpha1.RolloutStepCheck{}
				Expect(k8sClient.Get(ctx, key("api-step-1"), c)).To(Succeed())
				if r := ready(c); r != nil {
					return r.Status
				}
				return ""
			}, eventBound, 100*time.Millisecond).Should(Equal(metav1.ConditionTrue))

			// The generator of rollout-controller makes the HealthCheck: the gate hears of it.
			generatedCheck("api-step-1")
			Consistently(stalled, 2*time.Second, 200*time.Millisecond).Should(BeNil())
			time.Sleep(1200 * time.Millisecond)
			setStatus("api-step-1", func(st *kuberikrolloutv1alpha1.HealthCheckStatus, now metav1.Time) {
				st.Status, st.LastErrorTime, st.LastChangeTime, st.LastEvaluatedTime = kuberikrolloutv1alpha1.HealthStatusUnhealthy, &now, &now, &now
			})
			Eventually(func() string {
				if st := stalled(); st != nil {
					return st.Reason
				}
				return ""
			}, stepCheckPoll+eventBound, 200*time.Millisecond).Should(Equal(stalledReasonBakeFailed), "interval-driven like every step check: stepCheckPoll")
		})

		It("the Kruise Rollout appearing after the RolloutStepCheck makes it Ready, by a watch", func() {
			deployment(map[string]string{"app": "api"})
			startWakeManager(f.ns, "stepcheck")
			c := &rolloutv1alpha1.RolloutStepCheck{ObjectMeta: metav1.ObjectMeta{Name: "late", Namespace: f.ns},
				Spec: rolloutv1alpha1.RolloutStepCheckSpec{RolloutName: "late-kruise", StepIndex: 1}}
			Expect(k8sClient.Create(ctx, c)).To(Succeed())
			Eventually(func() string {
				got := &rolloutv1alpha1.RolloutStepCheck{}
				Expect(k8sClient.Get(ctx, key("late"), got)).To(Succeed())
				if r := ready(got); r != nil {
					return r.Reason
				}
				return ""
			}, eventBound, 100*time.Millisecond).Should(Equal(rolloutv1alpha1.ReasonRolloutNotFound))
			k := &kruiserolloutv1beta1.Rollout{}
			Expect(k8sClient.Get(ctx, key(f.kruiseRollout.Name), k)).To(Succeed())
			late := &kruiserolloutv1beta1.Rollout{ObjectMeta: metav1.ObjectMeta{Name: "late-kruise", Namespace: f.ns}, Spec: *k.Spec.DeepCopy()}
			Expect(k8sClient.Create(ctx, late)).To(Succeed())
			Eventually(func() string {
				got := &rolloutv1alpha1.RolloutStepCheck{}
				Expect(k8sClient.Get(ctx, key("late"), got)).To(Succeed())
				if r := ready(got); r != nil {
					return r.Reason
				}
				return ""
			}, eventBound, 100*time.Millisecond).Should(Equal(rolloutv1alpha1.ReasonStepCheckReady))
		})
	})
})

var _ client.Object = &rolloutv1alpha1.RolloutStepCheck{}
