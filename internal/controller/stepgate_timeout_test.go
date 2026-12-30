package controller

// The gate judges a step check with the one timeout rule
// (cutoff = the step's start, deadline = start + timeout).

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	rolloutv1alpha1 "github.com/kuberik/openkruise-controller/api/v1alpha1"
	kuberikrolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
)

var _ = Describe("the step gate and the bake timeout", func() {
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

	spec := &kuberikrolloutv1alpha1.BakeSpec{Time: &metav1.Duration{Duration: 2 * time.Minute}, Timeout: &metav1.Duration{Duration: 5 * time.Minute}}
	pendingNow := func(st *kuberikrolloutv1alpha1.HealthCheckStatus) {
		now := metav1.Now()
		st.Status = kuberikrolloutv1alpha1.HealthStatusPending
		st.LastEvaluatedTime, st.LastChangeTime = &now, &now
	}

	It("a step check that is not Baked within the step's start + timeout stalls the step", func() {
		f.check(ctx, "canary", "Pod", "1", spec)
		f.gate(ctx)
		f.seenAgo(ctx, 2, 4*time.Minute+30*time.Second)
		f.status(ctx, "canary", pendingNow)
		f.gate(ctx)
		Expect(f.stalledReason(ctx)).To(BeEmpty(), "4m30s of an absolute 5m: not yet")
		f.seenAgo(ctx, 2, 5*time.Minute+30*time.Second)
		f.status(ctx, "canary", pendingNow)
		f.gate(ctx)
		Expect(f.stalledReason(ctx)).To(Equal("BakeCheckFailed"))
	})
})
