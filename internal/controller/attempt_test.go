/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

package controller

import (
	"context"
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	rolloutv1alpha1 "github.com/kuberik/openkruise-controller/api/v1alpha1"
	kuberikrolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
	kruiserolloutv1beta1 "github.com/openkruise/kruise-rollout-api/rollouts/v1beta1"
)

// gateLabel selects the checks of the Rollout under test.
const gateLabel = "gate-test"

// setHistory publishes the attempt (and, for a patch, the release it was built on
// and the Rollout's bakePercent) the way the kuberik Rollout does, and selects the
// checks labelled gateLabel.
func (f *retryFixture) setHistory(ctx context.Context, attempt int64, patches string, percent *int32) {
	GinkgoHelper()
	Expect(k8sClient.Get(ctx, types.NamespacedName{Name: f.kuberikRollout.Name, Namespace: f.ns}, f.kuberikRollout)).To(Succeed())
	f.kuberikRollout.Spec.HealthCheckSelector = &kuberikrolloutv1alpha1.HealthCheckSelectorConfig{
		Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": gateLabel}},
	}
	f.kuberikRollout.Spec.Patches = nil
	if percent != nil {
		f.kuberikRollout.Spec.Patches = &kuberikrolloutv1alpha1.PatchRollout{BakePercent: percent}
	}
	Expect(k8sClient.Update(ctx, f.kuberikRollout)).To(Succeed())
	f.kuberikRollout.Status.History = []kuberikrolloutv1alpha1.DeploymentHistoryEntry{{
		Version:   kuberikrolloutv1alpha1.VersionInfo{Tag: "1.0.0", Patches: patches},
		Timestamp: metav1.NewTime(time.Now().Add(-time.Minute)),
		Attempt:   attempt,
	}}
	Expect(k8sClient.Status().Update(ctx, f.kuberikRollout)).To(Succeed())
}

// setPercent changes the Rollout's bakePercent after the fact.
func (f *retryFixture) setPercent(ctx context.Context, percent int32) {
	GinkgoHelper()
	Expect(k8sClient.Get(ctx, types.NamespacedName{Name: f.kuberikRollout.Name, Namespace: f.ns}, f.kuberikRollout)).To(Succeed())
	f.kuberikRollout.Spec.Patches = &kuberikrolloutv1alpha1.PatchRollout{BakePercent: &percent}
	Expect(k8sClient.Update(ctx, f.kuberikRollout)).To(Succeed())
}

// check creates a selected HealthCheck whose ResourceHealthCheck targets kind
// (Pod or Deployment); batch, when set, is the Kruise batch its pod selector names.
func (f *retryFixture) check(ctx context.Context, name, kind, batch string, bake *kuberikrolloutv1alpha1.BakeSpec) {
	GinkgoHelper()
	group := ""
	if kind == "Deployment" {
		group = "apps"
	}
	selector := &metav1.LabelSelector{MatchLabels: map[string]string{"app": "api"}}
	if batch != "" {
		selector.MatchLabels[batchIDLabel] = batch
	}
	Expect(k8sClient.Create(ctx, &kuberikrolloutv1alpha1.ResourceHealthCheck{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: f.ns},
		Spec: kuberikrolloutv1alpha1.ResourceHealthCheckSpec{Target: kuberikrolloutv1alpha1.ResourceTarget{
			Group: group, Kind: kind, Selector: selector}},
	})).To(Succeed())
	class := "kstatus"
	Expect(k8sClient.Create(ctx, &kuberikrolloutv1alpha1.HealthCheck{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: f.ns, Labels: map[string]string{"app": gateLabel}},
		Spec: kuberikrolloutv1alpha1.HealthCheckSpec{Class: &class, Bake: bake,
			SourceRef: &kuberikrolloutv1alpha1.HealthCheckSourceRef{APIVersion: "kuberik.com/v1alpha1", Kind: "ResourceHealthCheck", Name: name}},
	})).To(Succeed())
}

// status edits a check's status.
func (f *retryFixture) status(ctx context.Context, name string, edit func(*kuberikrolloutv1alpha1.HealthCheckStatus)) {
	GinkgoHelper()
	var hc kuberikrolloutv1alpha1.HealthCheck
	Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: f.ns, Name: name}, &hc)).To(Succeed())
	edit(&hc.Status)
	Expect(k8sClient.Status().Update(ctx, &hc)).To(Succeed())
}

// healthy makes a check Healthy since `since`, evaluated at `evaluated`.
func healthy(since, evaluated time.Time) func(*kuberikrolloutv1alpha1.HealthCheckStatus) {
	return func(st *kuberikrolloutv1alpha1.HealthCheckStatus) {
		st.Status = kuberikrolloutv1alpha1.HealthStatusHealthy
		s, e := metav1.NewTime(since), metav1.NewTime(evaluated)
		st.HealthySince, st.LastChangeTime, st.LastEvaluatedTime = &s, &s, &e
	}
}

// seenAgo sets stepSeenAt (what the gate records on its first reconcile of a
// paused step) to d ago, for the first step of the first canary revision.
func (f *retryFixture) seenAgo(ctx context.Context, attempt int64, d time.Duration) time.Time {
	GinkgoHelper()
	Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(f.kruiseRollout), f.kruiseRollout)).To(Succeed())
	at := time.Now().Add(-d)
	f.kruiseRollout.Annotations[stepStartAnnotation] = fmt.Sprintf("%s/0.%d/1@%s", testRev1, attempt, at.Format(time.RFC3339Nano))
	Expect(k8sClient.Update(ctx, f.kruiseRollout)).To(Succeed())
	return at
}

// setAutoRollback marks history[0] as an AutoRollback deploy.
func (f *retryFixture) setAutoRollback(ctx context.Context) {
	GinkgoHelper()
	Expect(k8sClient.Get(ctx, types.NamespacedName{Name: f.kuberikRollout.Name, Namespace: f.ns}, f.kuberikRollout)).To(Succeed())
	f.kuberikRollout.Status.History[0].DeployKind = kuberikrolloutv1alpha1.DeployKindAutoRollback
	Expect(k8sClient.Status().Update(ctx, f.kuberikRollout)).To(Succeed())
}

// setTest puts the step 1 RolloutTest at an attempt and phase.
func (f *retryFixture) setTest(ctx context.Context, attempt int64, phase rolloutv1alpha1.RolloutTestPhase) {
	GinkgoHelper()
	Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(f.rolloutTest), f.rolloutTest)).To(Succeed())
	f.rolloutTest.Status.ObservedAttempt = attempt
	f.rolloutTest.Status.Phase = phase
	Expect(k8sClient.Status().Update(ctx, f.rolloutTest)).To(Succeed())
}

func (f *retryFixture) gate(ctx context.Context) {
	GinkgoHelper()
	_, err := f.reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: f.kruiseRollout.Name, Namespace: f.ns}})
	Expect(err).NotTo(HaveOccurred())
}

func (f *retryFixture) kuberik(ctx context.Context) *kuberikrolloutv1alpha1.Rollout {
	GinkgoHelper()
	var r kuberikrolloutv1alpha1.Rollout
	Expect(k8sClient.Get(ctx, types.NamespacedName{Name: f.kuberikRollout.Name, Namespace: f.ns}, &r)).To(Succeed())
	return &r
}

func (f *retryFixture) kruise(ctx context.Context) *kruiserolloutv1beta1.Rollout {
	GinkgoHelper()
	var r kruiserolloutv1beta1.Rollout
	Expect(k8sClient.Get(ctx, types.NamespacedName{Name: f.kruiseRollout.Name, Namespace: f.ns}, &r)).To(Succeed())
	return &r
}

func (f *retryFixture) stepPauseSeconds(ctx context.Context) int32 {
	GinkgoHelper()
	return *f.kruise(ctx).Spec.Strategy.Canary.Steps[0].Pause.Duration
}

func (f *retryFixture) stalledReason(ctx context.Context) string {
	GinkgoHelper()
	for _, c := range f.kruise(ctx).Status.Conditions {
		if c.Type == "Stalled" && c.Status == corev1.ConditionTrue {
			return c.Reason
		}
	}
	return ""
}

var _ = Describe("RolloutStepGate gates on pod checks", func() {
	var (
		ctx context.Context
		f   *retryFixture
	)
	BeforeEach(func() {
		ctx = context.Background()
		f = newRetryFixture(ctx)
	})
	AfterEach(func() { f.cleanup(ctx) })

	paused := func() bool { return f.stepPauseSeconds(ctx) == 3600 }
	minutes := func(n int) *kuberikrolloutv1alpha1.BakeSpec {
		return &kuberikrolloutv1alpha1.BakeSpec{Time: &metav1.Duration{Duration: time.Duration(n) * time.Minute}}
	}
	pending := func(*kuberikrolloutv1alpha1.HealthCheckStatus) {}
	_ = pending
	setup := func() {
		f.setHistory(ctx, 2, "", nil)
		f.setTest(ctx, 2, rolloutv1alpha1.RolloutTestPhaseSucceeded)
	}

	It("a traffic-only step (no pod check) continues once its tests passed", func() {
		setup()
		f.gate(ctx)
		Expect(paused()).To(BeFalse())
	})

	It("a Deployment check, Pending while Kruise holds the Deployment, never blocks a step", func() {
		setup()
		f.check(ctx, "deploy", "Deployment", "", minutes(30))
		f.status(ctx, "deploy", func(st *kuberikrolloutv1alpha1.HealthCheckStatus) {
			st.Status = kuberikrolloutv1alpha1.HealthStatusPending
			now := metav1.Now()
			st.LastEvaluatedTime, st.LastChangeTime = &now, &now
		})
		f.gate(ctx)
		Expect(paused()).To(BeFalse())
	})

	It("a pod check gates the step until it has been Healthy for its bake length, counted from stepSeenAt", func() {
		setup()
		f.check(ctx, "canary", "Pod", "1", minutes(2))
		f.gate(ctx) // first sight records stepSeenAt
		seen := f.seenAgo(ctx, 2, 30*time.Second)
		f.status(ctx, "canary", healthy(seen.Add(-time.Hour), time.Now()))
		f.gate(ctx)
		Expect(paused()).To(BeTrue(), "30s of the 2m bake since the step was seen")
		seen = f.seenAgo(ctx, 2, 3*time.Minute)
		f.status(ctx, "canary", healthy(seen.Add(-time.Hour), time.Now()))
		f.gate(ctx)
		Expect(paused()).To(BeFalse())
	})

	It("a reading from before the step was seen does not count", func() {
		setup()
		f.check(ctx, "canary", "Pod", "1", nil)
		f.gate(ctx)
		seen := f.seenAgo(ctx, 2, time.Minute)
		f.status(ctx, "canary", healthy(seen.Add(-time.Hour), seen.Add(-time.Second)))
		f.gate(ctx)
		Expect(paused()).To(BeTrue())
		f.status(ctx, "canary", healthy(seen.Add(-time.Hour), time.Now()))
		f.gate(ctx)
		Expect(paused()).To(BeFalse())
	})

	It("a new pod restarts the step's bake (healthySince moved); Pending in the middle stops and subtracts nothing", func() {
		setup()
		f.check(ctx, "canary", "Pod", "1", &kuberikrolloutv1alpha1.BakeSpec{Time: &metav1.Duration{Duration: 4*time.Minute + 30*time.Second}})
		f.gate(ctx)
		seen := f.seenAgo(ctx, 2, 5*time.Minute)
		// A pod joined a minute into the step: the check has been Healthy for 4 minutes of the 4m30s.
		f.status(ctx, "canary", healthy(seen.Add(time.Minute), time.Now()))
		f.gate(ctx)
		Expect(paused()).To(BeTrue(), "4m of a 4m30s bake")
		// While it is Pending nothing continues, and nothing fails without a timeout.
		f.status(ctx, "canary", func(st *kuberikrolloutv1alpha1.HealthCheckStatus) {
			st.Status = kuberikrolloutv1alpha1.HealthStatusPending
		})
		f.gate(ctx)
		Expect(paused()).To(BeTrue())
		Expect(f.stalledReason(ctx)).To(BeEmpty())
		// Healthy for 4m30s since the join: baked, the Pending moment cost nothing.
		seen = f.seenAgo(ctx, 2, 5*time.Minute+30*time.Second)
		f.status(ctx, "canary", healthy(seen.Add(time.Minute), time.Now()))
		f.gate(ctx)
		Expect(paused()).To(BeFalse())
	})

	It("a crash stalls the Rollout: a gating check that failed after the step was seen", func() {
		setup()
		f.check(ctx, "canary", "Pod", "1", minutes(2))
		f.gate(ctx)
		seen := f.seenAgo(ctx, 2, time.Minute)
		f.status(ctx, "canary", func(st *kuberikrolloutv1alpha1.HealthCheckStatus) {
			st.Status = kuberikrolloutv1alpha1.HealthStatusUnhealthy
			now, errAt := metav1.Now(), metav1.NewTime(seen.Add(10*time.Second))
			st.LastEvaluatedTime, st.LastChangeTime, st.LastErrorTime = &now, &now, &errAt
		})
		f.gate(ctx)
		Expect(f.stalledReason(ctx)).To(Equal("BakeCheckFailed"))
		Expect(paused()).To(BeTrue())
	})

	It("an error from before the step was seen is an earlier step's, not this one's", func() {
		setup()
		f.check(ctx, "canary", "Pod", "1", nil)
		f.gate(ctx)
		seen := f.seenAgo(ctx, 2, time.Minute)
		f.status(ctx, "canary", func(st *kuberikrolloutv1alpha1.HealthCheckStatus) {
			healthy(seen.Add(-time.Hour), time.Now())(st)
			old := metav1.NewTime(seen.Add(-time.Minute))
			st.LastErrorTime = &old
		})
		f.gate(ctx)
		Expect(f.stalledReason(ctx)).To(BeEmpty())
		Expect(paused()).To(BeFalse())
	})

	It("a patch runs at the scaled length, latched for the canary revision", func() {
		pct := int32(25)
		f.setHistory(ctx, 2, "0.9.0", &pct)
		f.setTest(ctx, 2, rolloutv1alpha1.RolloutTestPhaseSucceeded)
		f.check(ctx, "canary", "Pod", "1", minutes(8)) // 2m when scaled to 25%
		f.gate(ctx)
		Expect(f.kruise(ctx).Annotations[bakePercentAnnotation]).To(Equal(testRev1 + "@25"))
		seen := f.seenAgo(ctx, 2, 3*time.Minute)
		f.status(ctx, "canary", healthy(seen.Add(-time.Hour), time.Now()))
		f.setPercent(ctx, 100) // a later change does not reach a canary already in flight
		f.gate(ctx)
		Expect(paused()).To(BeFalse(), "3m of a 2m scaled bake")
	})

	It("a release that is not a patch runs at the full length", func() {
		pct := int32(25)
		f.setHistory(ctx, 2, "", &pct)
		f.setTest(ctx, 2, rolloutv1alpha1.RolloutTestPhaseSucceeded)
		f.check(ctx, "canary", "Pod", "1", minutes(8))
		f.gate(ctx)
		Expect(f.kruise(ctx).Annotations[bakePercentAnnotation]).To(Equal(testRev1 + "@0"))
		seen := f.seenAgo(ctx, 2, 3*time.Minute)
		f.status(ctx, "canary", healthy(seen.Add(-time.Hour), time.Now()))
		f.gate(ctx)
		Expect(paused()).To(BeTrue())
	})

	It("a check that names the step's batch gates only that step, and alone", func() {
		setup()
		f.check(ctx, "batch-1", "Pod", "1", minutes(1))
		f.check(ctx, "batch-2", "Pod", "2", minutes(1))
		f.check(ctx, "all-pods", "Pod", "", minutes(30))
		f.gate(ctx)
		seen := f.seenAgo(ctx, 2, 2*time.Minute)
		f.status(ctx, "batch-1", healthy(seen.Add(-time.Hour), time.Now()))
		// batch-2 has no pods yet and the unscoped check has not baked: neither gates step 1.
		f.gate(ctx)
		Expect(paused()).To(BeFalse())
	})

	It("a batch check that is not Baked holds its own step", func() {
		setup()
		f.check(ctx, "batch-1", "Pod", "1", minutes(5))
		f.gate(ctx)
		seen := f.seenAgo(ctx, 2, 2*time.Minute)
		f.status(ctx, "batch-1", healthy(seen.Add(-time.Hour), time.Now()))
		f.gate(ctx)
		Expect(paused()).To(BeTrue())
	})

	It("a pod check that names no batch gates no step, whatever other batches exist", func() {
		setup()
		f.check(ctx, "batch-2", "Pod", "2", minutes(1))
		f.check(ctx, "all-pods", "Pod", "", minutes(5))
		f.gate(ctx)
		Expect(paused()).To(BeFalse(), "neither names batch 1: no check gates step 1")
	})

	// The cutoff of step N is when its scale-up began, not when Kruise paused it.
	Context("on step 2", func() {
		toStep2 := func() {
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(f.kruiseRollout), f.kruiseRollout)).To(Succeed())
			d := int32(3600)
			f.kruiseRollout.Spec.Strategy.Canary.Steps = append(f.kruiseRollout.Spec.Strategy.Canary.Steps,
				kruiserolloutv1beta1.CanaryStep{Pause: kruiserolloutv1beta1.RolloutPause{Duration: &d}})
			Expect(k8sClient.Update(ctx, f.kruiseRollout)).To(Succeed())
			f.kruiseRollout.Status.CanaryStatus.CurrentStepIndex = 2
			f.kruiseRollout.Status.CurrentStepIndex = 2
			Expect(k8sClient.Status().Update(ctx, f.kruiseRollout)).To(Succeed())
		}
		paused2 := func() bool { return *f.kruise(ctx).Spec.Strategy.Canary.Steps[1].Pause.Duration == 3600 }
		continuedAgo := func(d time.Duration) time.Time {
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(f.kruiseRollout), f.kruiseRollout)).To(Succeed())
			at := time.Now().Add(-d)
			f.kruiseRollout.Annotations[stepContinuedAnnotation] = fmt.Sprintf("%s/0.2/1@%s", testRev1, at.Format(time.RFC3339Nano))
			Expect(k8sClient.Update(ctx, f.kruiseRollout)).To(Succeed())
			return at
		}
		BeforeEach(func() {
			setup()
			toStep2()
			f.check(ctx, "canary", "Pod", "2", nil)
		})

		It("a crash during the step's scale-up, before Kruise paused it, stalls it", func() {
			cont := continuedAgo(5 * time.Minute)
			f.gate(ctx) // first sight of step 2 is now, long after the crash below
			f.status(ctx, "canary", func(st *kuberikrolloutv1alpha1.HealthCheckStatus) {
				healthy(time.Now().Add(-time.Minute), time.Now())(st)
				e := metav1.NewTime(cont.Add(30 * time.Second))
				st.LastErrorTime = &e
			})
			f.gate(ctx)
			Expect(f.stalledReason(ctx)).To(Equal("BakeCheckFailed"))
			Expect(paused2()).To(BeTrue())
		})

		It("an error from before the previous step continued is an earlier step's", func() {
			cont := continuedAgo(5 * time.Minute)
			f.gate(ctx)
			f.status(ctx, "canary", func(st *kuberikrolloutv1alpha1.HealthCheckStatus) {
				healthy(time.Now().Add(-time.Minute), time.Now())(st)
				e := metav1.NewTime(cont.Add(-30 * time.Second))
				st.LastErrorTime = &e
			})
			f.gate(ctx)
			Expect(f.stalledReason(ctx)).To(BeEmpty())
			Expect(paused2()).To(BeFalse())
		})

		It("records when it lets a step continue", func() {
			f.gate(ctx)
			Expect(paused2()).To(BeTrue(), "a pod check that has not reported holds the step")
			f.status(ctx, "canary", healthy(time.Now().Add(-time.Hour), time.Now().Add(time.Second)))
			Eventually(func() bool { f.gate(ctx); return paused2() }, 5*time.Second, 200*time.Millisecond).Should(BeFalse())
			_, ok := stepNote(f.kruise(ctx), stepContinuedAnnotation, testRev1, Try{0, 2}, 2)
			Expect(ok).To(BeTrue())
		})
	})

	// The generator's labels say what a check watches, the sourceRef is the fallback.
	Context("with the generator's labels on the checks", func() {
		labelled := func(name, kind, batch string) {
			class := "kstatus"
			labels := map[string]string{"app": gateLabel, kuberikrolloutv1alpha1.ResourceTargetKindLabel: kind}
			if batch != "" {
				labels[kuberikrolloutv1alpha1.ResourceTargetBatchLabel] = batch
			}
			Expect(k8sClient.Create(ctx, &kuberikrolloutv1alpha1.HealthCheck{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: f.ns, Labels: labels},
				Spec: kuberikrolloutv1alpha1.HealthCheckSpec{Class: &class, Bake: minutes(5),
					SourceRef: &kuberikrolloutv1alpha1.HealthCheckSourceRef{APIVersion: "kuberik.com/v1alpha1", Kind: "ResourceHealthCheck", Name: name}},
			})).To(Succeed())
		}
		It("a labelled pod check gates without reading its ResourceHealthCheck, and a Deployment label never does", func() {
			setup()
			labelled("pods", "Pod", "1")
			labelled("deploy", "Deployment", "")
			f.gate(ctx)
			seen := f.seenAgo(ctx, 2, 2*time.Minute)
			f.status(ctx, "pods", healthy(seen.Add(-time.Hour), time.Now()))
			f.gate(ctx)
			Expect(paused()).To(BeTrue(), "2m of the pod check's 5m bake; the Deployment check, never Healthy, does not hold it")
			seen = f.seenAgo(ctx, 2, 6*time.Minute)
			f.status(ctx, "pods", healthy(seen.Add(-time.Hour), time.Now()))
			f.gate(ctx)
			Expect(paused()).To(BeFalse())
		})
		It("the batch label scopes a pod check to its step", func() {
			setup()
			labelled("batch-1", "Pod", "1")
			labelled("batch-2", "Pod", "2")
			f.gate(ctx)
			seen := f.seenAgo(ctx, 2, 6*time.Minute)
			f.status(ctx, "batch-1", healthy(seen.Add(-time.Hour), time.Now()))
			f.gate(ctx)
			Expect(paused()).To(BeFalse(), "batch-2 has not baked, but it is not step 1's")
		})
	})

	It("records the times it keeps in whole seconds", func() {
		setup()
		f.gate(ctx)
		Expect(strings.SplitN(f.kruise(ctx).Annotations[stepStartAnnotation], "@", 2)[1]).NotTo(ContainSubstring("."))
	})

	It("a failed kuberik Rollout stalls the step even with automatic rollback off, and never continues", func() {
		setup()
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: f.kuberikRollout.Name, Namespace: f.ns}, f.kuberikRollout)).To(Succeed())
		failedStatus := kuberikrolloutv1alpha1.BakeStatusFailed
		f.kuberikRollout.Status.History[0].BakeStatus = &failedStatus
		Expect(k8sClient.Status().Update(ctx, f.kuberikRollout)).To(Succeed())
		f.gate(ctx) // no gating check at all: the step would otherwise continue
		Expect(f.stalledReason(ctx)).To(Equal("RolloutFailed"))
		Expect(paused()).To(BeTrue())
		By("an AutoRollback attempt that failed stalls too")
		f.setAutoRollback(ctx)
		f.gate(ctx)
		Expect(f.stalledReason(ctx)).To(Equal("RolloutFailed"))
		Expect(paused()).To(BeTrue())
	})

	It("a RolloutFailed stall is stamped with the failed entry's own time, so a late read never makes it newer than the next deploy", func() {
		setup()
		failedAt := time.Now().Add(-40 * time.Second).Truncate(time.Second)
		kr := f.kuberik(ctx)
		failedStatus := kuberikrolloutv1alpha1.BakeStatusFailed
		kr.Status.History[0].BakeStatus = &failedStatus
		end := metav1.NewTime(failedAt)
		kr.Status.History[0].BakeEndTime = &end
		Expect(k8sClient.Status().Update(ctx, kr)).To(Succeed())
		f.gate(ctx) // the gate reads the failed entry after a follow-up deploy happened (a deploy 10s ago)
		var stalled *kruiserolloutv1beta1.RolloutCondition
		for _, c := range f.kruise(ctx).Status.Conditions {
			if c.Type == "Stalled" && c.Status == corev1.ConditionTrue {
				c := c
				stalled = &c
			}
		}
		Expect(stalled).NotTo(BeNil())
		Expect(stalled.Reason).To(Equal("RolloutFailed"))
		nextDeploy := time.Now().Add(-10 * time.Second)
		Expect(stalled.LastTransitionTime.Time).To(BeTemporally("==", failedAt))
		Expect(stalled.LastTransitionTime.Time.After(nextDeploy)).To(BeFalse(), "never after the next release's cutoff")
	})

	It("a RolloutFailed stall does not outlive its attempt: a retry (new attempt, not failed) clears it", func() {
		setup()
		kr := f.kuberik(ctx)
		failedStatus := kuberikrolloutv1alpha1.BakeStatusFailed
		kr.Status.History[0].BakeStatus = &failedStatus
		Expect(k8sClient.Status().Update(ctx, kr)).To(Succeed())
		f.gate(ctx)
		Expect(f.stalledReason(ctx)).To(Equal("RolloutFailed"))
		By("a retry: the same canary revision, the next attempt, the bake running again")
		f.setHistory(ctx, 3, "", nil)
		f.setTest(ctx, 3, rolloutv1alpha1.RolloutTestPhaseSucceeded)
		f.gate(ctx)
		Expect(f.stalledReason(ctx)).To(BeEmpty(), "the stall belonged to attempt 2")
		By("a new canary revision clears it too")
		kr = f.kuberik(ctx)
		kr.Status.History[0].BakeStatus = &failedStatus
		Expect(k8sClient.Status().Update(ctx, kr)).To(Succeed())
		f.gate(ctx)
		Expect(f.stalledReason(ctx)).To(Equal("RolloutFailed"))
		k := f.kruise(ctx)
		k.Status.CanaryStatus.CanaryRevision = "rev-2"
		Expect(k8sClient.Status().Update(ctx, k)).To(Succeed())
		kr = f.kuberik(ctx)
		kr.Status.History[0].BakeStatus = nil
		Expect(k8sClient.Status().Update(ctx, kr)).To(Succeed())
		f.gate(ctx)
		Expect(f.stalledReason(ctx)).To(BeEmpty())
	})

	It("an invalid healthCheckSelector stalls the step with a reason instead of passing it", func() {
		setup()
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: f.kuberikRollout.Name, Namespace: f.ns}, f.kuberikRollout)).To(Succeed())
		f.kuberikRollout.Spec.HealthCheckSelector = &kuberikrolloutv1alpha1.HealthCheckSelectorConfig{
			Selector: &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "app", Operator: "Bogus"}}},
		}
		Expect(k8sClient.Update(ctx, f.kuberikRollout)).To(Succeed())
		f.gate(ctx)
		Expect(f.stalledReason(ctx)).To(Equal("InvalidHealthCheckSelector"))
		Expect(paused()).To(BeTrue())
	})

	It("clears the Stalled of a failed attempt once the new attempt's gating checks do not fail", func() {
		setup()
		f.check(ctx, "canary", "Pod", "1", nil)
		f.gate(ctx)
		seen := f.seenAgo(ctx, 2, time.Minute)
		f.status(ctx, "canary", func(st *kuberikrolloutv1alpha1.HealthCheckStatus) {
			healthy(seen.Add(-time.Hour), time.Now())(st)
			e := metav1.NewTime(seen.Add(time.Second))
			st.LastErrorTime = &e
		})
		f.gate(ctx)
		Expect(f.stalledReason(ctx)).To(Equal("BakeCheckFailed"))
		f.setHistory(ctx, 3, "", nil) // a retry: a new attempt and a new cutoff
		f.setTest(ctx, 3, rolloutv1alpha1.RolloutTestPhaseSucceeded)
		f.seenAgo(ctx, 3, 30*time.Second)
		f.status(ctx, "canary", healthy(time.Now().Add(-time.Hour), time.Now()))
		f.gate(ctx)
		Expect(f.stalledReason(ctx)).To(BeEmpty())
		Expect(paused()).To(BeFalse())
	})

	It("clears a Stalled left from before the upgrade when the current attempt has no failure", func() {
		f.setStalled(ctx, "StepReadyTimeoutExceeded", time.Now().Add(-time.Hour))
		f.setHistory(ctx, 1, "", nil)
		f.gate(ctx)
		Expect(f.stalledReason(ctx)).To(BeEmpty())
	})

	It("waits for the step's RolloutTests of the current attempt", func() {
		f.setHistory(ctx, 2, "", nil)
		f.setTest(ctx, 1, rolloutv1alpha1.RolloutTestPhaseSucceeded) // a result of the previous attempt
		f.gate(ctx)
		Expect(paused()).To(BeTrue())
		f.setTest(ctx, 2, rolloutv1alpha1.RolloutTestPhaseRunning)
		f.gate(ctx)
		Expect(paused()).To(BeTrue())
		f.setTest(ctx, 2, rolloutv1alpha1.RolloutTestPhaseSucceeded)
		f.gate(ctx)
		Expect(paused()).To(BeFalse())
	})

	It("does not count a test of (40,3) as passed for (41,1): a new deployment starts at attempt 1", func() {
		f.setHistory(ctx, 1, "", nil)
		dep := int64(41)
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: f.kuberikRollout.Name, Namespace: f.ns}, f.kuberikRollout)).To(Succeed())
		f.kuberikRollout.Status.History[0].ID = &dep
		Expect(k8sClient.Status().Update(ctx, f.kuberikRollout)).To(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(f.rolloutTest), f.rolloutTest)).To(Succeed())
		f.rolloutTest.Status.ObservedAttempt, f.rolloutTest.Status.ObservedDeployment = 3, 40
		f.rolloutTest.Status.Phase = rolloutv1alpha1.RolloutTestPhaseSucceeded
		Expect(k8sClient.Status().Update(ctx, f.rolloutTest)).To(Succeed())
		f.gate(ctx)
		Expect(paused()).To(BeTrue(), "a result of (40,3) must not release (41,1)")
		f.rolloutTest.Status.ObservedAttempt, f.rolloutTest.Status.ObservedDeployment = 1, 41
		Expect(k8sClient.Status().Update(ctx, f.rolloutTest)).To(Succeed())
		f.gate(ctx)
		Expect(paused()).To(BeFalse())
	})

	It("counts a Skipped test of the current attempt as passed", func() {
		f.setHistory(ctx, 2, "", nil)
		f.setTest(ctx, 2, rolloutv1alpha1.RolloutTestPhaseSkipped)
		f.gate(ctx)
		Expect(paused()).To(BeFalse())
	})

	It("sets Stalled RolloutTestFailed on a failed test of the current attempt", func() {
		f.setHistory(ctx, 2, "", nil)
		f.setTest(ctx, 2, rolloutv1alpha1.RolloutTestPhaseFailed)
		f.gate(ctx)
		Expect(f.stalledReason(ctx)).To(Equal("RolloutTestFailed"))
		Expect(paused()).To(BeTrue())
	})

	It("continues an AutoRollback attempt as soon as Kruise pauses", func() {
		f.setHistory(ctx, 2, "", nil)
		f.check(ctx, "canary", "Pod", "1", minutes(30))
		f.setAutoRollback(ctx)
		f.setTest(ctx, 1, rolloutv1alpha1.RolloutTestPhasePending)
		f.gate(ctx)
		Expect(paused()).To(BeFalse())
	})

	It("keeps the legacy step timers on the legacy path", func() {
		f.setHistory(ctx, 2, "", nil) // the checks path would continue (vacuous)
		f.setTest(ctx, 2, rolloutv1alpha1.RolloutTestPhaseSucceeded)
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(f.kruiseRollout), f.kruiseRollout)).To(Succeed())
		f.kruiseRollout.Annotations["rollout.kuberik.io/step-1-bake-time"] = "1h"
		Expect(k8sClient.Update(ctx, f.kruiseRollout)).To(Succeed())
		f.gate(ctx)
		f.gate(ctx)
		Expect(paused()).To(BeTrue())
	})

	It("keeps the old behaviour for a kuberik Rollout that has not written an attempt", func() {
		// attempt 0: the timers and tests decide, as before.
		f.setHistory(ctx, 0, "", nil)
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(f.rolloutTest), f.rolloutTest)).To(Succeed())
		f.rolloutTest.Status.Phase = rolloutv1alpha1.RolloutTestPhaseSucceeded
		f.rolloutTest.Status.ObservedCanaryRevision = testRev1
		Expect(k8sClient.Status().Update(ctx, f.rolloutTest)).To(Succeed())
		f.gate(ctx) // records the step start time
		f.gate(ctx) // test passed, no bake time: approves
		Expect(f.stepPauseSeconds(ctx)).To(BeZero())
	})
})

// The checks that gate step N are the generated checks of the RolloutStepChecks of the
// Kruise Rollout and the pod checks the kuberik Rollout selects that name batch N.
var _ = Describe("RolloutStepGate with checks the kuberik Rollout selects", func() {
	var (
		ctx context.Context
		f   *retryFixture
	)
	BeforeEach(func() {
		ctx = context.Background()
		f = newRetryFixture(ctx)
		f.setHistory(ctx, 2, "", nil)
		f.setTest(ctx, 2, rolloutv1alpha1.RolloutTestPhaseSucceeded)
	})
	AfterEach(func() { f.cleanup(ctx) })

	paused := func() bool { return f.stepPauseSeconds(ctx) == 3600 }
	minutes := func(n int) *kuberikrolloutv1alpha1.BakeSpec {
		return &kuberikrolloutv1alpha1.BakeSpec{Time: &metav1.Duration{Duration: time.Duration(n) * time.Minute}}
	}
	// batchCheck is a hand-written pod check naming a Kruise batch; the labels say whether
	// the kuberik Rollout selects it (app=gateLabel) or not.
	batchCheck := func(name, batch string, lbl map[string]string) {
		GinkgoHelper()
		class := "kstatus"
		l := map[string]string{kuberikrolloutv1alpha1.ResourceTargetKindLabel: "Pod"}
		if batch != "" {
			l[kuberikrolloutv1alpha1.ResourceTargetBatchLabel] = batch
		}
		for k, v := range lbl {
			l[k] = v
		}
		Expect(k8sClient.Create(ctx, &kuberikrolloutv1alpha1.HealthCheck{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: f.ns, Labels: l},
			Spec: kuberikrolloutv1alpha1.HealthCheckSpec{Class: &class, Bake: minutes(5),
				SourceRef: &kuberikrolloutv1alpha1.HealthCheckSourceRef{APIVersion: "kuberik.com/v1alpha1", Kind: "ResourceHealthCheck", Name: name}},
		})).To(Succeed())
	}
	selected := map[string]string{"app": gateLabel}

	It("a step is gated by its batch check, selected by the kuberik Rollout", func() {
		batchCheck("api-step-1", "1", selected)
		batchCheck("api-step-2", "2", selected)
		f.gate(ctx)
		Expect(paused()).To(BeTrue(), "the step check has not baked")
		seen := f.seenAgo(ctx, 2, 6*time.Minute)
		f.status(ctx, "api-step-1", healthy(seen.Add(-time.Hour), time.Now()))
		f.gate(ctx)
		Expect(paused()).To(BeFalse(), "step 1's batch check baked; step 2's is not its business")
	})

	It("a check that observes nothing never lets the current step continue", func() {
		batchCheck("api-step-1", "1", selected)
		seen := f.seenAgo(ctx, 2, 6*time.Minute)
		f.status(ctx, "api-step-1", func(st *kuberikrolloutv1alpha1.HealthCheckStatus) {
			now := metav1.NewTime(time.Now())
			// Pending, evaluated after the cutoff, zero members: bake.Evaluate says NotApplicable.
			st.Status = kuberikrolloutv1alpha1.HealthStatusPending
			st.LastEvaluatedTime, st.LastChangeTime = &now, &now
			st.Observed = &kuberikrolloutv1alpha1.HealthCheckObserved{Hash: "empty", Since: metav1.NewTime(seen.Add(-time.Hour)), Count: 0}
		})
		f.gate(ctx)
		Expect(paused()).To(BeTrue(), "an empty check of the current step is not satisfied: the step's pods are not labelled yet")
		Expect(f.stalledReason(ctx)).To(BeEmpty(), "waiting, not stalled")
	})

	It("a first deploy or rollback completes: a batch check the Rollout does not select never holds it", func() {
		batchCheck("api-step-1", "1", map[string]string{"kuberik.com/scope": "step"}) // selected by nobody
		f.setAutoRollback(ctx)
		f.gate(ctx)
		Expect(paused()).To(BeFalse())
	})

	It("no other source: a check the Rollout does not select does not gate, whatever annotates the Kruise Rollout", func() {
		batchCheck("api-step-1", "1", map[string]string{"kuberik.com/scope": "step"})
		k := f.kruise(ctx)
		k.Annotations["rollout.kuberik.io/step-health-check-selector"] = `{"matchLabels":{"kuberik.com/scope":"step"}}`
		Expect(k8sClient.Update(ctx, k)).To(Succeed())
		f.gate(ctx)
		Expect(paused()).To(BeFalse())
		Expect(f.stalledReason(ctx)).To(BeEmpty())
	})

	It("a selected pod check that names no batch gates no step", func() {
		batchCheck("api-canary", "", selected)
		f.gate(ctx)
		Expect(paused()).To(BeFalse())
	})
})

var _ = Describe("RolloutTest runs per attempt", func() {
	var (
		ctx context.Context
		f   *retryFixture
	)
	BeforeEach(func() {
		ctx = context.Background()
		f = newRetryFixture(ctx)
	})
	AfterEach(func() { f.cleanup(ctx) })

	reconcileTest := func(times int) {
		GinkgoHelper()
		for i := 0; i < times; i++ {
			_, err := f.testReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(f.rolloutTest)})
			Expect(err).NotTo(HaveOccurred())
		}
	}
	jobs := func() []batchv1.Job {
		GinkgoHelper()
		var l batchv1.JobList
		Expect(k8sClient.List(ctx, &l, client.InNamespace(f.ns))).To(Succeed())
		return l.Items
	}
	get := func() *rolloutv1alpha1.RolloutTest {
		GinkgoHelper()
		var rt rolloutv1alpha1.RolloutTest
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(f.rolloutTest), &rt)).To(Succeed())
		return &rt
	}

	It("labels the Job with the attempt and records observedAttempt", func() {
		f.setHistory(ctx, 2, "", nil)
		reconcileTest(3) // reset to the attempt, then create the Job
		rt := get()
		Expect(rt.Status.ObservedAttempt).To(Equal(int64(2)))
		Expect(rt.Labels).To(HaveKeyWithValue(AttemptLabel, "2"))
		Expect(jobs()).To(HaveLen(1))
		Expect(jobs()[0].Labels).To(HaveKeyWithValue(AttemptLabel, "2"))
		Expect(rt.Status.Phase).To(Equal(rolloutv1alpha1.RolloutTestPhasePending))
	})

	It("ignores a Job of an older attempt and does not copy its result", func() {
		f.setHistory(ctx, 2, "", nil)
		reconcileTest(1) // reset to attempt 2
		old := &batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{
				Name: "app-test-old", Namespace: f.ns,
				Labels: map[string]string{rolloutTestJobLabel: f.rolloutTest.Name, AttemptLabel: "1", "rollout.kuberik.io/canary-revision": testRev1},
			},
			Spec: f.rolloutTest.Spec.JobTemplate,
		}
		Expect(k8sClient.Create(ctx, old)).To(Succeed())
		now := metav1.NewTime(time.Now())
		old.Status.StartTime = &now
		old.Status.Active = 1
		Expect(k8sClient.Status().Update(ctx, old)).To(Succeed())

		reconcileTest(1)
		rt := get()
		Expect(rt.Status.JobName).NotTo(Equal("app-test-old"))
		Expect(rt.Status.Phase).NotTo(Equal(rolloutv1alpha1.RolloutTestPhaseRunning))
		var got batchv1.Job
		err := k8sClient.Get(ctx, types.NamespacedName{Name: "app-test-old", Namespace: f.ns}, &got)
		Expect(err == nil && got.DeletionTimestamp == nil).To(BeFalse(), fmt.Sprintf("old Job should be deleted: %v", err))
	})

	It("resets a finished test and reruns it when the attempt bumps", func() {
		f.setHistory(ctx, 1, "", nil)
		reconcileTest(3)
		Expect(jobs()).To(HaveLen(1))
		firstJob := jobs()[0].Name
		// The run of attempt 1 failed.
		rt := get()
		rt.Status.Phase = rolloutv1alpha1.RolloutTestPhaseFailed
		rt.Status.Conditions = []metav1.Condition{{Type: "Failed", Status: metav1.ConditionTrue, Reason: "JobFailed", LastTransitionTime: metav1.Now()}}
		Expect(k8sClient.Status().Update(ctx, rt)).To(Succeed())

		f.setHistory(ctx, 2, "", nil)
		reconcileTest(1)
		rt = get()
		Expect(rt.Status.ObservedAttempt).To(Equal(int64(2)))
		Expect(rt.Status.Phase).To(Equal(rolloutv1alpha1.RolloutTestPhaseWaitingForStep))
		Expect(rt.Status.Conditions).To(BeEmpty())
		Expect(rt.Labels).To(HaveKeyWithValue(AttemptLabel, "2"))
		for _, j := range jobs() {
			if j.Name == firstJob {
				Expect(j.DeletionTimestamp).NotTo(BeNil())
			}
		}

		reconcileTest(2)
		var live []batchv1.Job
		for _, j := range jobs() {
			if j.DeletionTimestamp == nil {
				live = append(live, j)
			}
		}
		Expect(live).To(HaveLen(1))
		Expect(live[0].Name).NotTo(Equal(firstJob))
		Expect(live[0].Labels).To(HaveKeyWithValue(AttemptLabel, "2"))
		Expect(get().Status.Phase).To(Equal(rolloutv1alpha1.RolloutTestPhasePending))
	})

	It("skip mode: the retry that bumps the attempt marks the test Skipped for the new attempt without rerunning it", func() {
		f.setHistory(ctx, 1, "", nil)
		reconcileTest(3)
		Expect(jobs()).To(HaveLen(1))
		rt := get()
		rt.Status.Phase = rolloutv1alpha1.RolloutTestPhaseFailed
		rt.Status.Conditions = []metav1.Condition{{Type: "Failed", Status: metav1.ConditionTrue, Reason: "JobFailed", LastTransitionTime: metav1.Now()}}
		Expect(k8sClient.Status().Update(ctx, rt)).To(Succeed())

		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(f.kuberikRollout), f.kuberikRollout)).To(Succeed())
		f.kuberikRollout.Annotations = map[string]string{rolloutv1alpha1.RetryModeAnnotation: rolloutv1alpha1.RetryModeSkip}
		Expect(k8sClient.Update(ctx, f.kuberikRollout)).To(Succeed())
		f.setHistory(ctx, 2, "", nil)

		reconcileTest(3)
		rt = get()
		Expect(rt.Status.Phase).To(Equal(rolloutv1alpha1.RolloutTestPhaseSkipped))
		Expect(rt.Status.ObservedAttempt).To(Equal(int64(2)))
		Expect(rt.Labels).To(HaveKeyWithValue(AttemptLabel, "2"))
		for _, j := range jobs() {
			Expect(j.DeletionTimestamp).NotTo(BeNil(), "no Job is created for a skipped test")
		}

		// The gate clears the annotation once the test is at the current attempt.
		f.setHistory(ctx, 2, "", nil)
		f.gate(ctx)
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(f.kuberikRollout), f.kuberikRollout)).To(Succeed())
		Expect(f.kuberikRollout.Annotations).NotTo(HaveKey(rolloutv1alpha1.RetryModeAnnotation))
	})

	It("skip mode: the retry-mode annotation survives the gate until the test controller has skipped for the new attempt", func() {
		f.setHistory(ctx, 1, "", nil)
		reconcileTest(3)
		rt := get()
		rt.Status.Phase = rolloutv1alpha1.RolloutTestPhaseFailed
		rt.Status.Conditions = []metav1.Condition{{Type: "Failed", Status: metav1.ConditionTrue, Reason: "JobFailed", LastTransitionTime: metav1.Now()}}
		Expect(k8sClient.Status().Update(ctx, rt)).To(Succeed())

		// The user annotates mode and retry together; the gate runs before the
		// retry has bumped the attempt, with the test already at the current attempt.
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(f.kuberikRollout), f.kuberikRollout)).To(Succeed())
		f.kuberikRollout.Annotations = map[string]string{
			rolloutv1alpha1.RetryModeAnnotation:    rolloutv1alpha1.RetryModeSkip,
			kuberikrolloutv1alpha1.RetryAnnotation: "true",
		}
		Expect(k8sClient.Update(ctx, f.kuberikRollout)).To(Succeed())
		f.gate(ctx)
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(f.kuberikRollout), f.kuberikRollout)).To(Succeed())
		Expect(f.kuberikRollout.Annotations).To(HaveKey(rolloutv1alpha1.RetryModeAnnotation))

		// The retry is consumed (annotation removed) but the test controller has not run yet.
		delete(f.kuberikRollout.Annotations, kuberikrolloutv1alpha1.RetryAnnotation)
		Expect(k8sClient.Update(ctx, f.kuberikRollout)).To(Succeed())
		f.gate(ctx)
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(f.kuberikRollout), f.kuberikRollout)).To(Succeed())
		Expect(f.kuberikRollout.Annotations).To(HaveKey(rolloutv1alpha1.RetryModeAnnotation))

		// Attempt bumps; the test controller reads mode and attempt together and skips.
		f.setHistory(ctx, 2, "", nil)
		reconcileTest(1)
		Expect(get().Status.Phase).To(Equal(rolloutv1alpha1.RolloutTestPhaseSkipped))
		f.gate(ctx)
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(f.kuberikRollout), f.kuberikRollout)).To(Succeed())
		Expect(f.kuberikRollout.Annotations).NotTo(HaveKey(rolloutv1alpha1.RetryModeAnnotation))
	})

	// annotate sets (value != nil) or removes (value == nil) one annotation on the kuberik Rollout.
	annotate := func(key string, value *string) {
		GinkgoHelper()
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(f.kuberikRollout), f.kuberikRollout)).To(Succeed())
		if f.kuberikRollout.Annotations == nil {
			f.kuberikRollout.Annotations = map[string]string{}
		}
		if value == nil {
			delete(f.kuberikRollout.Annotations, key)
		} else {
			f.kuberikRollout.Annotations[key] = *value
		}
		Expect(k8sClient.Update(ctx, f.kuberikRollout)).To(Succeed())
	}
	hasMode := func() bool {
		GinkgoHelper()
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(f.kuberikRollout), f.kuberikRollout)).To(Succeed())
		_, ok := f.kuberikRollout.Annotations[rolloutv1alpha1.RetryModeAnnotation]
		return ok
	}
	skip, yes := rolloutv1alpha1.RetryModeSkip, "true"

	// Both orders of mode and retry, with the test already Skipped by an earlier retry.
	for _, order := range []string{"mode then retry", "retry then mode"} {
		It("skip mode, "+order+": the mode survives until the test is skipped for a later attempt", func() {
			f.setHistory(ctx, 1, "", nil)
			reconcileTest(3)
			rt := get()
			rt.Status.Phase = rolloutv1alpha1.RolloutTestPhaseSkipped // skipped by an earlier retry
			Expect(k8sClient.Status().Update(ctx, rt)).To(Succeed())

			if order == "mode then retry" {
				annotate(rolloutv1alpha1.RetryModeAnnotation, &skip)
				f.gate(ctx)
				f.gate(ctx)
				Expect(hasMode()).To(BeTrue(), "Skipped tests at the attempt the mode was seen at must not clear it")
				annotate(kuberikrolloutv1alpha1.RetryAnnotation, &yes)
			} else {
				annotate(kuberikrolloutv1alpha1.RetryAnnotation, &yes)
				f.gate(ctx)
				annotate(rolloutv1alpha1.RetryModeAnnotation, &skip)
			}
			f.gate(ctx)
			annotate(kuberikrolloutv1alpha1.RetryAnnotation, nil) // consumed, bump not visible yet
			f.gate(ctx)
			Expect(hasMode()).To(BeTrue(), "no bump yet: still the same attempt")

			f.setHistory(ctx, 2, "", nil)
			reconcileTest(1)
			Expect(get().Status.Phase).To(Equal(rolloutv1alpha1.RolloutTestPhaseSkipped))
			Expect(get().Status.ObservedAttempt).To(Equal(int64(2)))
			f.gate(ctx)
			Expect(hasMode()).To(BeFalse(), "skipped for a later attempt: cleared")
			Expect(f.kuberikRollout.Annotations).NotTo(HaveKey(retryModeSeenAnnotation))
		})
	}

	It("does not reset backwards when the kuberik Rollout read is behind the test", func() {
		f.setHistory(ctx, 5, "", nil)
		reconcileTest(3)
		Expect(jobs()).To(HaveLen(1))
		jobName := jobs()[0].Name
		f.setHistory(ctx, 4, "", nil) // a stale read
		reconcileTest(2)
		rt := get()
		Expect(rt.Status.ObservedAttempt).To(Equal(int64(5)))
		Expect(rt.Status.Phase).To(Equal(rolloutv1alpha1.RolloutTestPhasePending))
		Expect(jobs()).To(HaveLen(1))
		Expect(jobs()[0].Name).To(Equal(jobName))
		Expect(jobs()[0].DeletionTimestamp).To(BeNil())
	})

	It("does not label or reset tests outside Kuberik's bake engine", func() {
		f.setHistory(ctx, 0, "", nil)
		reconcileTest(1)
		Expect(jobs()).To(HaveLen(1))
		Expect(jobs()[0].Labels).NotTo(HaveKey(AttemptLabel))
		Expect(get().Status.ObservedAttempt).To(BeZero())
	})
})

// R7-1: a crash during a step's scale-up (the step is not paused yet) is judged at once.
var _ = Describe("RolloutStepGate judges the step checks continuously", func() {
	var (
		ctx context.Context
		f   *retryFixture
	)
	BeforeEach(func() {
		ctx = context.Background()
		f = newRetryFixture(ctx)
		f.setHistory(ctx, 2, "", nil)
		f.setTest(ctx, 2, rolloutv1alpha1.RolloutTestPhaseSucceeded)
		f.check(ctx, "canary", "Pod", "1", &kuberikrolloutv1alpha1.BakeSpec{Time: &metav1.Duration{Duration: 2 * time.Minute}})
		upgrading := f.kruise(ctx)
		upgrading.Status.CanaryStatus.CurrentStepState = "StepUpgrade"
		Expect(k8sClient.Status().Update(ctx, upgrading)).To(Succeed())
	})
	AfterEach(func() { f.cleanup(ctx) })

	crash := func(at time.Time) {
		f.status(ctx, "canary", func(st *kuberikrolloutv1alpha1.HealthCheckStatus) {
			st.Status = kuberikrolloutv1alpha1.HealthStatusUnhealthy
			now, errAt := metav1.Now(), metav1.NewTime(at)
			st.LastEvaluatedTime, st.LastChangeTime, st.LastErrorTime = &now, &now, &errAt
		})
	}
	reconcile := func() ctrl.Result {
		GinkgoHelper()
		res, err := f.reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(f.kruiseRollout)})
		Expect(err).NotTo(HaveOccurred())
		return res
	}

	It("stalls with BakeCheckFailed right away while the step is still upgrading, and polls while it is not", func() {
		Expect(reconcile().RequeueAfter).To(BeNumerically(">", 0), "a running canary is looked at again")
		Expect(f.stalledReason(ctx)).To(BeEmpty())
		seen := f.seenAgo(ctx, 2, time.Minute)
		crash(seen.Add(10 * time.Second))
		reconcile()
		Expect(f.stalledReason(ctx)).To(Equal("BakeCheckFailed"))
		Expect(f.kruise(ctx).Status.CanaryStatus.CurrentStepState).To(Equal(kruiserolloutv1beta1.CanaryStepState("StepUpgrade")))
	})

	It("does not fail on an error from before the step began", func() {
		reconcile()
		seen := f.seenAgo(ctx, 2, time.Minute)
		crash(seen.Add(-time.Minute))
		f.status(ctx, "canary", healthy(seen.Add(-time.Hour), time.Now()))
		reconcile()
		Expect(f.stalledReason(ctx)).To(BeEmpty())
	})

	It("a check of an earlier step that fails during a later step stalls too, against that step's own cutoff", func() {
		// Step 2 is current; the batch-1 check belongs to step 1, which began 10 minutes ago.
		Expect(k8sClient.Delete(ctx, &kuberikrolloutv1alpha1.HealthCheck{ObjectMeta: metav1.ObjectMeta{Name: "canary", Namespace: f.ns}})).To(Succeed())
		f.check(ctx, "batch-1", "Pod", "1", nil)
		k := f.kruise(ctx)
		d := int32(3600)
		k.Spec.Strategy.Canary.Steps = append(k.Spec.Strategy.Canary.Steps, kruiserolloutv1beta1.CanaryStep{Pause: kruiserolloutv1beta1.RolloutPause{Duration: &d}})
		Expect(k8sClient.Update(ctx, k)).To(Succeed())
		k = f.kruise(ctx)
		k.Status.CanaryStatus.CurrentStepIndex, k.Status.CurrentStepIndex = 2, 2
		Expect(k8sClient.Status().Update(ctx, k)).To(Succeed())
		step1 := time.Now().Add(-10 * time.Minute)
		step2 := time.Now().Add(-2 * time.Minute)
		k = f.kruise(ctx)
		k.Annotations[stepStartsAnnotation] = fmt.Sprintf("%s/0.2:1@%s", testRev1, step1.Format(time.RFC3339Nano))
		k.Annotations[stepContinuedAnnotation] = fmt.Sprintf("%s/0.2/1@%s", testRev1, step2.Format(time.RFC3339Nano))
		Expect(k8sClient.Update(ctx, k)).To(Succeed())
		f.status(ctx, "batch-1", func(st *kuberikrolloutv1alpha1.HealthCheckStatus) {
			st.Status = kuberikrolloutv1alpha1.HealthStatusUnhealthy
			now, errAt := metav1.Now(), metav1.NewTime(step1.Add(5*time.Minute))
			st.LastEvaluatedTime, st.LastChangeTime, st.LastErrorTime = &now, &now, &errAt
		})
		reconcile()
		Expect(f.stalledReason(ctx)).To(Equal("BakeCheckFailed"))
	})

	It("an AutoRollback attempt is not judged", func() {
		f.setAutoRollback(ctx)
		reconcile()
		seen := f.seenAgo(ctx, 2, time.Minute)
		crash(seen.Add(10 * time.Second))
		reconcile()
		Expect(f.stalledReason(ctx)).To(BeEmpty())
	})
})

var _ = Describe("RolloutStepGate HealthCheck mapping", func() {
	It("maps a generated step check to the Kruise Rollout it names", func() {
		ctx := context.Background()
		f := newRetryFixture(ctx)
		defer f.cleanup(ctx)
		hc := &kuberikrolloutv1alpha1.HealthCheck{ObjectMeta: metav1.ObjectMeta{Name: "x", Namespace: f.ns,
			Labels: map[string]string{rolloutv1alpha1.StepCheckRolloutLabel: f.kruiseRollout.Name}}}
		Expect(f.reconciler.findKruiseRolloutsForHealthCheck(ctx, hc)).To(ConsistOf(reconcile.Request{NamespacedName: client.ObjectKeyFromObject(f.kruiseRollout)}))
		hc.Labels = nil
		Expect(f.reconciler.findKruiseRolloutsForHealthCheck(ctx, hc)).To(BeEmpty())
	})
})

// R8-1: the real-cluster sequence. Option A (annotated step checks with batch labels),
// no override of the recorded step start, the check's error written after the gate first saw the step.
var _ = Describe("RolloutStepGate R8-1 crash during scale-up on the option A setup", func() {
	var (
		ctx context.Context
		f   *retryFixture
	)
	BeforeEach(func() {
		ctx = context.Background()
		f = newRetryFixture(ctx)
		f.setHistory(ctx, 12, "", nil)
		Expect(k8sClient.Delete(ctx, f.rolloutTest)).To(Succeed())
		class := "kstatus"
		for _, b := range []string{"1", "2", "3"} {
			Expect(k8sClient.Create(ctx, &kuberikrolloutv1alpha1.HealthCheck{
				ObjectMeta: metav1.ObjectMeta{Name: "api-step-" + b, Namespace: f.ns, Labels: map[string]string{
					"app": gateLabel, kuberikrolloutv1alpha1.ResourceTargetKindLabel: "Pod", kuberikrolloutv1alpha1.ResourceTargetBatchLabel: b}},
				Spec: kuberikrolloutv1alpha1.HealthCheckSpec{Class: &class, Bake: &kuberikrolloutv1alpha1.BakeSpec{Time: &metav1.Duration{Duration: 30 * time.Second}}},
			})).To(Succeed())
			f.status(ctx, "api-step-"+b, healthy(time.Now().Add(-time.Hour), time.Now().Add(-time.Hour)))
		}
		up := f.kruise(ctx)
		up.Status.CanaryStatus.CurrentStepState = "StepUpgrade"
		up.Status.CurrentStepState = "StepUpgrade"
		Expect(k8sClient.Status().Update(ctx, up)).To(Succeed())
	})
	AfterEach(func() { f.cleanup(ctx) })

	It("stalls BakeCheckFailed when the step check goes Unhealthy while the step upgrades", func() {
		res, err := f.reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(f.kruiseRollout)})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(BeNumerically(">", 0))
		time.Sleep(2 * time.Second)
		f.status(ctx, "api-step-1", func(st *kuberikrolloutv1alpha1.HealthCheckStatus) {
			st.Status = kuberikrolloutv1alpha1.HealthStatusUnhealthy
			now := metav1.NewTime(time.Now().Truncate(time.Second))
			st.LastEvaluatedTime, st.LastChangeTime, st.LastErrorTime = &now, &now, &now
		})
		_, err = f.reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(f.kruiseRollout)})
		Expect(err).NotTo(HaveOccurred())
		Expect(f.stalledReason(ctx)).To(Equal("BakeCheckFailed"))
	})

	// The sequence of the demo (run 8): the kuberik Rollout reads the same crash in its
	// own check in the same second, fails the attempt and rolls back; the gate's
	// view then is the failed attempt, and the rollback's canary replaces the stall.
	It("stalls RolloutFailed when the kuberik Rollout fails the attempt first, and lets the rollback's canary go", func() {
		_, err := f.reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(f.kruiseRollout)})
		Expect(err).NotTo(HaveOccurred())
		kr := f.kuberik(ctx)
		failed := kuberikrolloutv1alpha1.BakeStatusFailed
		kr.Status.History[0].BakeStatus = &failed
		Expect(k8sClient.Status().Update(ctx, kr)).To(Succeed())
		f.gate(ctx)
		Expect(f.stalledReason(ctx)).To(Equal("RolloutFailed"))

		// AutoRollback: a new attempt, and Kruise starts a canary of the previous revision.
		kr = f.kuberik(ctx)
		kr.Status.History = append([]kuberikrolloutv1alpha1.DeploymentHistoryEntry{{
			Version: kuberikrolloutv1alpha1.VersionInfo{Tag: "0.9.0"}, Timestamp: metav1.Now(), Attempt: 13,
			DeployKind: kuberikrolloutv1alpha1.DeployKindAutoRollback,
		}}, kr.Status.History...)
		Expect(k8sClient.Status().Update(ctx, kr)).To(Succeed())
		k := f.kruise(ctx)
		k.Status.CanaryStatus.CanaryRevision = "rollbackrev"
		Expect(k8sClient.Status().Update(ctx, k)).To(Succeed())
		f.gate(ctx)
		Expect(f.stalledReason(ctx)).To(BeEmpty())
	})
})

// R8-1, driven by a real manager: nothing but the controller's own triggers (the
// Kruise Rollout's events and the gate's requeue) may wake the gate during the step's
// scale-up, where no event of the Kruise Rollout or the checks reaches it.
var _ = Describe("RolloutStepGate R8-1 with a running controller", func() {
	It("stalls a step that crashes while it upgrades, with no reconcile requested by the test", func() {
		ctx := context.Background()
		f := newRetryFixture(ctx)
		defer f.cleanup(ctx)
		f.setHistory(ctx, 12, "", nil)
		Expect(k8sClient.Delete(ctx, f.rolloutTest)).To(Succeed())
		class := "kstatus"
		for _, b := range []string{"1", "2", "3"} {
			Expect(k8sClient.Create(ctx, &kuberikrolloutv1alpha1.HealthCheck{
				ObjectMeta: metav1.ObjectMeta{Name: "api-step-" + b, Namespace: f.ns, Labels: map[string]string{
					"app": gateLabel, kuberikrolloutv1alpha1.ResourceTargetKindLabel: "Pod", kuberikrolloutv1alpha1.ResourceTargetBatchLabel: b}},
				Spec: kuberikrolloutv1alpha1.HealthCheckSpec{Class: &class, Bake: &kuberikrolloutv1alpha1.BakeSpec{Time: &metav1.Duration{Duration: 30 * time.Second}}},
			})).To(Succeed())
			f.status(ctx, "api-step-"+b, healthy(time.Now().Add(-time.Hour), time.Now().Add(-time.Hour)))
		}

		mctx, stop := context.WithCancel(ctx)
		defer stop()
		skip := true
		mgr, err := ctrl.NewManager(cfg, ctrl.Options{
			Scheme:     scheme.Scheme,
			Metrics:    metricsserver.Options{BindAddress: "0"},
			Controller: ctrlconfig.Controller{SkipNameValidation: &skip},
			// Only this test's namespace: envtest keeps the objects of every earlier test
			// (no namespace controller), and the legacy ones among them reconcile in a hot
			// loop that starves the single worker, depending on the spec order.
			Cache: cache.Options{DefaultNamespaces: map[string]cache.Config{f.ns: {}}},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect((&RolloutStepGateReconciler{Client: mgr.GetClient(), Scheme: mgr.GetScheme(), Recorder: mgr.GetEventRecorderFor("t")}).SetupWithManager(mgr)).To(Succeed()) //nolint:staticcheck // SA1019
		go func() { defer GinkgoRecover(); _ = mgr.Start(mctx) }()

		// Kruise starts the canary: step 1 scales up and does not become ready.
		up := f.kruise(ctx)
		up.Status.CanaryStatus.CurrentStepState = "StepUpgrade"
		up.Status.CurrentStepState = "StepUpgrade"
		Expect(k8sClient.Status().Update(ctx, up)).To(Succeed())
		time.Sleep(3 * time.Second)
		// The pod crash loops: the check writes its error. Nothing else happens.
		f.status(ctx, "api-step-1", func(st *kuberikrolloutv1alpha1.HealthCheckStatus) {
			st.Status = kuberikrolloutv1alpha1.HealthStatusUnhealthy
			now := metav1.NewTime(time.Now().Truncate(time.Second))
			st.LastEvaluatedTime, st.LastChangeTime, st.LastErrorTime = &now, &now, &now
		})
		Eventually(func() string { return f.stalledReason(ctx) }, 40*time.Second, time.Second).Should(Equal("BakeCheckFailed"))
	})
})
