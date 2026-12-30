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
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	k8sptr "k8s.io/utils/ptr"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	kustomizev1 "github.com/fluxcd/kustomize-controller/api/v1"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	rolloutv1alpha1 "github.com/kuberik/openkruise-controller/api/v1alpha1"
	kuberikrolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
	"github.com/kuberik/rollout-controller/pkg/bake"
	kruiserolloutv1beta1 "github.com/openkruise/kruise-rollout-api/rollouts/v1beta1"
)

const (
	// Annotation keys for step configuration (user-set)
	annotationStepReadyTimeoutPrefix = "rollout.kuberik.io/step-%d-ready-timeout"
	annotationStepBakeTimePrefix     = "rollout.kuberik.io/step-%d-bake-time"

	// Internal annotation keys (controller-managed)
	// Store when the step started (when we first entered this step)
	internalAnnotationStepStartedAtPrefix = "internal.rollout.kuberik.io/step-%d-started-at"
	// Store when the step became ready for approval (step paused AND all tests passed)
	internalAnnotationStepReadyAtPrefix = "internal.rollout.kuberik.io/step-%d-ready-at"
	// Store the last canary revision we processed for this step
	internalAnnotationStepLastRevisionPrefix = "internal.rollout.kuberik.io/step-%d-last-revision"
	// Store the last step index we processed (to detect step changes)
	internalAnnotationLastStepIndex = "internal.rollout.kuberik.io/last-step-index"

	// kuberikBakeHealthyConditionType is a non-standard condition set on the Kruise Rollout
	// to surface bake-failure blocking state. Unlike the Stalled condition, this does not
	// trigger the retry machinery — it exists solely for observability when canary progression
	// is blocked by a kuberik Rollout bake failure.
	kuberikBakeHealthyConditionType = kruiserolloutv1beta1.RolloutConditionType("KuberikBakeHealthy")
)

// RolloutStepGateReconciler reconciles Rollout steps with auto-approval logic
type RolloutStepGateReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	// Recorder emits the StallPending event; nil emits none.
	Recorder record.EventRecorder
	// Reader reads the kuberik Rollout live, just before a stall is written (the manager's
	// API reader); nil uses Client, which is what tests without a manager use.
	Reader client.Reader
}

func (r *RolloutStepGateReconciler) reader() client.Reader {
	if r.Reader != nil {
		return r.Reader
	}
	return r.Client
}

// attemptCutoff is when the kuberik Rollout's current attempt began: the deploy, or the
// retry that followed it. The same instant its bake judges every check against.
func attemptCutoff(kr *kuberikrolloutv1alpha1.Rollout) time.Time {
	if kr == nil || len(kr.Status.History) == 0 {
		return time.Time{}
	}
	h := kr.Status.History[0]
	cutoff := h.Timestamp.Time
	if h.LastRetryTimestamp != nil && h.LastRetryTimestamp.After(cutoff) {
		cutoff = h.LastRetryTimestamp.Time
	}
	return cutoff
}

// attemptMoved says whether the kuberik Rollout is no longer at the attempt the gate
// read: another deploy or a retry was written since.
func attemptMoved(read, live *kuberikrolloutv1alpha1.Rollout) bool {
	if len(read.Status.History) == 0 || len(live.Status.History) == 0 {
		return len(read.Status.History) != len(live.Status.History)
	}
	a, b := read.Status.History[0], live.Status.History[0]
	return a.Attempt != b.Attempt || !sameID(a.ID, b.ID) || !a.Timestamp.Equal(&b.Timestamp) ||
		(a.LastRetryTimestamp == nil) != (b.LastRetryTimestamp == nil) ||
		(a.LastRetryTimestamp != nil && !a.LastRetryTimestamp.Equal(b.LastRetryTimestamp))
}

func sameID(a, b *int64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// causalStall is the transition time of a stall written for evidence that belongs to the
// kuberik Rollout's current attempt: the evidence's own time, but never at or before the
// attempt's cutoff, since evidence labelled with attempt N happened after attempt N began
// and a reader compares the stamp with that cutoff strictly (a failure in the same second
// as the cutoff would otherwise wait for the 10 minute default). Never the clock.
func causalStall(evidence time.Time, cutoff time.Time) *metav1.Time {
	at := evidence
	if floor := cutoff.Add(time.Second); at.Before(floor) {
		at = floor
	}
	t := metav1.NewTime(at)
	return &t
}

// +kubebuilder:rbac:groups=rollouts.kruise.io,resources=rollouts,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=rollouts.kruise.io,resources=rollouts/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=rollout.kuberik.com,resources=rollouttests,verbs=get;list;watch
// +kubebuilder:rbac:groups=kuberik.com,resources=rollouts,verbs=get;list;watch;patch;update
// +kubebuilder:rbac:groups=kuberik.com,resources=healthchecks,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=kuberik.com,resources=resourcehealthchecks,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch
// +kubebuilder:rbac:groups=kustomize.toolkit.fluxcd.io,resources=kustomizations,verbs=get;list;watch
// +kubebuilder:rbac:groups=source.toolkit.fluxcd.io,resources=ocirepositories,verbs=get;list;watch

// Reconcile is part of the main kubernetes reconciliation loop
func (r *RolloutStepGateReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	var rollout kruiserolloutv1beta1.Rollout
	if err := r.Get(ctx, req.NamespacedName, &rollout); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// Only handle canary rollouts
	if rollout.Status.CanaryStatus == nil {
		return ctrl.Result{}, nil
	}

	currentStepIndex := rollout.Status.CanaryStatus.CurrentStepIndex
	if currentStepIndex <= 0 {
		return ctrl.Result{}, nil
	}

	// Rollout is done — clear any lingering Stalled condition and stop monitoring.
	// "Completed" means the final step finished; "Healthy" means the whole rollout
	// succeeded. Neither state should trigger the timeout machinery.
	currentStepState := rollout.Status.CanaryStatus.CurrentStepState
	// A last step that is Completed is not a finished canary: the workload may still be
	// rolling out (phase not Healthy yet), and pods that start crashing then must still
	// fail the checks of every step. A kuberik-managed Kruise Rollout keeps being
	// judged until Kruise reports Healthy.
	if !canaryFinished(&rollout) && currentStepState == kruiserolloutv1beta1.CanaryStepStateCompleted {
		kr, err := findKuberikRollout(ctx, r.Client, &rollout, r.findKuberikRolloutForKustomization)
		if err != nil {
			log.Error(err, "failed to resolve the kuberik Rollout")
			return ctrl.Result{RequeueAfter: 5 * time.Second}, err
		}
		if _, ok := currentTry(kr); ok && !r.hasLegacyStepTimers(&rollout, currentStepIndex) {
			return r.reconcileFromChecks(ctx, &rollout, kr)
		}
	}
	if rollout.Status.Phase == kruiserolloutv1beta1.RolloutPhaseHealthy || currentStepState == kruiserolloutv1beta1.CanaryStepStateCompleted {
		if r.clearStalledCondition(&rollout) {
			log.Info("Clearing Stalled condition on completed/healthy rollout",
				"phase", rollout.Status.Phase,
				"stepState", currentStepState)
			if err := r.Status().Update(ctx, &rollout); err != nil {
				log.Error(err, "failed to clear Stalled condition on completed rollout")
				return ctrl.Result{RequeueAfter: 5 * time.Second}, err
			}
		}
		return ctrl.Result{}, nil
	}

	currentRevision := rollout.Status.CanaryStatus.CanaryRevision
	lastRevisionStr := r.getStepAnnotation(&rollout, currentStepIndex, internalAnnotationStepLastRevisionPrefix)

	// Clear Stalled at TOP if context changed (triggered by external change: new canary/step/revision)
	// Check if existing Stalled condition has a different canary revision in its message
	if rollout.Status.Conditions != nil {
		for _, condition := range rollout.Status.Conditions {
			if condition.Type == kruiserolloutv1beta1.RolloutConditionType("Stalled") && condition.Status == corev1.ConditionTrue {
				stalledRevision := r.extractCanaryRevisionFromMessage(condition.Message)
				if stalledRevision != "" && stalledRevision != currentRevision {
					log.Info("Clearing Stalled condition - new canary detected",
						"stalledCanary", stalledRevision,
						"currentCanary", currentRevision)
					if r.clearStalledCondition(&rollout) {
						if err := r.Status().Update(ctx, &rollout); err != nil {
							log.Error(err, "failed to clear Stalled condition")
							return ctrl.Result{RequeueAfter: 5 * time.Second}, err
						}
					}
				}
				break
			}
		}
	}

	// A kuberik Rollout that manages this Kruise Rollout decides the step through
	// its selected checks and the attempt it publishes. Read it once; everything
	// below comes from this copy.
	kr, err := findKuberikRollout(ctx, r.Client, &rollout, r.findKuberikRolloutForKustomization)
	if err != nil {
		log.Error(err, "failed to resolve the kuberik Rollout")
		return ctrl.Result{RequeueAfter: 5 * time.Second}, err
	}
	if _, ok := currentTry(kr); ok && !r.hasLegacyStepTimers(&rollout, currentStepIndex) {
		return r.reconcileFromChecks(ctx, &rollout, kr)
	}

	// Check kuberik rollout bake status
	bakeFailed, bakeMessage, err := r.getBakeFailureStatus(ctx, &rollout)
	if err != nil {
		log.Error(err, "failed to check kuberik rollout bake status")
		return ctrl.Result{RequeueAfter: 5 * time.Second}, err
	}
	log.V(1).Info("Bake status check", "bakeFailed", bakeFailed, "message", bakeMessage)

	// Determine retry cutoff from the matching kuberik Rollout. If a retry was
	// requested more recently than the Stalled condition was set, unwind the
	// stalled state: reset failed RolloutTests for the current step, then clear
	// the Stalled condition. Tests whose Failed condition transitioned before the
	// cutoff are treated as pending by evaluateTests (see below) to prevent
	// immediate re-stall during the reset window.
	kuberikRollout, retryCutoff, retryMode, err := r.getKuberikRetryCutoff(ctx, &rollout)
	if err != nil {
		log.Error(err, "failed to fetch kuberik rollout retry timestamp")
		return ctrl.Result{RequeueAfter: 5 * time.Second}, err
	}
	// Apply retry side-effects unconditionally when a retryCutoff exists. Must run
	// outside the stalledBefore branch below: when bakeFailed=true drives the
	// deadline-exceeded → clearStalled feedback loop (line 458 else), Stalled is
	// False at the moment of retry visibility, so stalledBefore returns false and
	// the retry branch is skipped. Without unconditional application, step-started-at
	// stays stale (deadline immediately re-exceeded) and Cancelled/Failed tests
	// never reset (step never progresses) — both defeat the retry. All three
	// helpers below are idempotent on stable state:
	//   - resetStepDeadlineForRetry: no-op when step-started-at already matches retryCutoff.
	//   - resetFailedTestsForStep: only mutates tests where isStaleFailedTest is true;
	//     post-reset phase is WaitingForStep/Skipped so the predicate is false.
	//   - clearKuberikRetryModeAnnotation: no-op when the annotation is absent.
	// Order is preserved from the original retry branch: tests reset before retry-mode
	// annotation clear, so a transient failure leaves retry-mode set and the next
	// reconcile re-enters this block to finish the cleanup.
	if retryCutoff != nil {
		if err := r.resetStepDeadlineForRetry(ctx, &rollout, currentStepIndex, retryCutoff); err != nil {
			log.Error(err, "failed to refresh step deadline for retry")
			return ctrl.Result{RequeueAfter: 5 * time.Second}, err
		}
		if err := r.resetFailedTestsForStep(ctx, rollout.Namespace, rollout.Name, currentStepIndex, retryCutoff, retryMode); err != nil {
			log.Error(err, "failed to reset failed RolloutTests for retry")
			return ctrl.Result{RequeueAfter: 5 * time.Second}, err
		}
		if kuberikRollout != nil {
			if err := clearKuberikRetryModeAnnotation(ctx, r.Client, kuberikRollout); err != nil {
				log.Error(err, "failed to clear retry-mode annotation on kuberik Rollout")
				return ctrl.Result{RequeueAfter: 5 * time.Second}, err
			}
		}
		if err := r.Get(ctx, req.NamespacedName, &rollout); err != nil {
			return ctrl.Result{}, err
		}
	}
	if retryCutoff != nil && r.stalledBefore(&rollout, retryCutoff) {
		log.Info("Retry postdates Stalled condition, clearing it",
			"retryCutoff", retryCutoff.Format(time.RFC3339),
			"mode", retryMode)
		if r.clearStalledCondition(&rollout) {
			if err := r.Status().Update(ctx, &rollout); err != nil {
				log.Error(err, "failed to clear Stalled condition during retry")
				return ctrl.Result{RequeueAfter: 5 * time.Second}, err
			}
		}
		// Refetch to get a clean status view for the remainder of the reconcile.
		if err := r.Get(ctx, req.NamespacedName, &rollout); err != nil {
			return ctrl.Result{}, err
		}
	}

	// Handle revision annotation updates
	if lastRevisionStr != "" && lastRevisionStr != currentRevision {
		log.Info("New rollout version detected",
			"step", currentStepIndex,
			"oldRevision", lastRevisionStr,
			"newRevision", currentRevision)

		// Update the last revision annotation
		if err := r.setStepAnnotation(ctx, &rollout, currentStepIndex, internalAnnotationStepLastRevisionPrefix, currentRevision); err != nil {
			log.Error(err, "failed to update last revision annotation")
			return ctrl.Result{RequeueAfter: 5 * time.Second}, err
		}
		// Also clear the ready-at annotation since this is a new rollout
		if err := r.cleanupStepAnnotations(ctx, &rollout, currentStepIndex); err != nil {
			log.Error(err, "failed to cleanup step annotations for new revision")
			// Non-fatal, continue
		}

		// Clear any existing Stalled condition unconditionally as we have a new revision
		if r.clearStalledCondition(&rollout) {
			log.Info("Clearing Stalled condition for new revision")
			if err := r.Status().Update(ctx, &rollout); err != nil {
				log.Error(err, "failed to clear Stalled condition for new revision")
				return ctrl.Result{RequeueAfter: 5 * time.Second}, err
			}
		}

		// Refetch rollout after updates
		if err := r.Get(ctx, req.NamespacedName, &rollout); err != nil {
			return ctrl.Result{}, err
		}
	} else if lastRevisionStr == "" && currentRevision != "" {
		// First time processing this revision, record it
		if err := r.setStepAnnotation(ctx, &rollout, currentStepIndex, internalAnnotationStepLastRevisionPrefix, currentRevision); err != nil {
			log.Error(err, "failed to set last revision annotation")
			// Non-fatal, continue
		}
		// Refetch after update
		if err := r.Get(ctx, req.NamespacedName, &rollout); err != nil {
			return ctrl.Result{}, err
		}
	}

	// Update last step index annotation and record step start time (only if changed)
	if rollout.Annotations == nil {
		rollout.Annotations = make(map[string]string)
	}
	lastStepIndexStr := rollout.Annotations[internalAnnotationLastStepIndex]
	if lastStepIndexStr != fmt.Sprintf("%d", currentStepIndex) {
		// Step changed, clean up annotations for all other steps
		if err := r.cleanupStepAnnotationsForOtherSteps(ctx, &rollout, currentStepIndex); err != nil {
			log.Error(err, "failed to cleanup annotations for other steps")
			// Non-fatal, continue
		} else {
			// Refetch rollout after cleanup to ensure we have latest state
			if err := r.Get(ctx, req.NamespacedName, &rollout); err != nil {
				return ctrl.Result{}, err
			}
		}

		// Record when this step started
		now := time.Now()
		rollout.Annotations[internalAnnotationLastStepIndex] = fmt.Sprintf("%d", currentStepIndex)
		startedAtKey := fmt.Sprintf(internalAnnotationStepStartedAtPrefix, currentStepIndex)
		rollout.Annotations[startedAtKey] = now.Format(time.RFC3339)
		// Also clear ready-at annotation since this is a new step
		readyAtKey := fmt.Sprintf(internalAnnotationStepReadyAtPrefix, currentStepIndex)
		delete(rollout.Annotations, readyAtKey)
		if err := r.Update(ctx, &rollout); err != nil {
			log.Error(err, "failed to update step index and start time annotations")
			// Non-fatal, continue
		} else {
			// Refetch rollout after update
			if err := r.Get(ctx, req.NamespacedName, &rollout); err != nil {
				return ctrl.Result{}, err
			}
		}
	}

	// Check if this step has auto-approval configuration
	readyTimeoutStr := r.getStepAnnotation(&rollout, currentStepIndex, annotationStepReadyTimeoutPrefix)
	var readyTimeout time.Duration
	if readyTimeoutStr != "" {
		var err error
		readyTimeout, err = time.ParseDuration(readyTimeoutStr)
		if err != nil {
			log.Error(err, "invalid step-ready-timeout duration", "step", currentStepIndex, "value", readyTimeoutStr)
			return ctrl.Result{}, nil
		}
	} else {
		// Default to infinite timeout (100 years) when no annotation is set
		readyTimeout = 100 * 365 * 24 * time.Hour
	}

	// Get step-bake-time if configured
	bakeTimeStr := r.getStepAnnotation(&rollout, currentStepIndex, annotationStepBakeTimePrefix)
	var bakeTime time.Duration
	if bakeTimeStr != "" {
		bakeTime, err = time.ParseDuration(bakeTimeStr)
		if err != nil {
			log.Error(err, "invalid step-bake-time duration", "step", currentStepIndex, "value", bakeTimeStr)
			return ctrl.Result{}, nil
		}
	}

	// Check if step is actually paused (in StepPaused state)
	isStepPaused := r.isStepPaused(&rollout)

	// Get all RolloutTests for this step
	tests, err := r.getRolloutTestsForStep(ctx, rollout.Namespace, rollout.Name, currentStepIndex)
	if err != nil {
		return ctrl.Result{}, err
	}

	// Filter tests that match the current canary revision
	var relevantTests []rolloutv1alpha1.RolloutTest
	for _, test := range tests {
		if test.Status.ObservedCanaryRevision == currentRevision || currentRevision == "" {
			relevantTests = append(relevantTests, test)
		}
	}

	// Evaluate test status.
	// If no RolloutTests exist for this step and a positive step-bake-time is configured,
	// treat tests as implicitly passed so bake-time can still gate auto-approval.
	// Without bake-time, preserve the existing behavior of waiting for tests.
	allPassed := false
	anyFailedTests := false
	failedTestName := ""
	if len(tests) == 0 {
		allPassed = bakeTime > 0
	} else {
		allPassed, anyFailedTests, failedTestName = r.evaluateTests(relevantTests, retryCutoff)
	}
	// A step check of this step (a RolloutStepCheck, or a pod check the kuberik Rollout selects
	// that names the batch) is one more thing the legacy timers wait for.
	if attempt, ok := currentTry(kr); ok && allPassed && !anyFailedTests {
		v, err := r.stepVerdict(ctx, &rollout, kr, currentRevision, attempt, false, currentStepIndex)
		if err != nil {
			return ctrl.Result{RequeueAfter: 5 * time.Second}, err
		}
		allPassed = allPassed && v.allBaked && v.invalidSelector == ""
	}
	anyFailed := anyFailedTests || bakeFailed

	now := time.Now()

	// Get when the step started
	startedAtStr := r.getStepAnnotation(&rollout, currentStepIndex, internalAnnotationStepStartedAtPrefix)
	var startedAt time.Time
	if startedAtStr == "" {
		// Step start time not recorded yet, record it now
		startedAt = now
		if err := r.setStepAnnotation(ctx, &rollout, currentStepIndex, internalAnnotationStepStartedAtPrefix, startedAt.Format(time.RFC3339)); err != nil {
			return ctrl.Result{}, err
		}
		log.Info("Step start time recorded - returning early for requeue", "step", currentStepIndex, "startedAt", startedAt)
		return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
	} else {
		var err error
		startedAt, err = time.Parse(time.RFC3339, startedAtStr)
		if err != nil {
			log.Error(err, "invalid started-at timestamp, resetting", "step", currentStepIndex)
			startedAt = now
			if err := r.setStepAnnotation(ctx, &rollout, currentStepIndex, internalAnnotationStepStartedAtPrefix, startedAt.Format(time.RFC3339)); err != nil {
				return ctrl.Result{}, err
			}
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}
	}

	// Calculate deadline from when step started
	deadline := startedAt.Add(readyTimeout)

	// Determine when the step became ready for approval
	readyAtStr := r.getStepAnnotation(&rollout, currentStepIndex, internalAnnotationStepReadyAtPrefix)
	var readyAt time.Time

	stepIsReady := false

	// If already ready (annotation set) OR conditions met within deadline
	// Note: We keep readyAt if it was previously set AND tests are still passing, even if past deadline
	// The cleanup logic below (lines 300-318) will clear readyAt if tests fail
	if isStepPaused && allPassed && !bakeFailed && (deadline.After(now) || readyAtStr != "") {
		// Both conditions are met now or were met previously
		stepIsReady = true
		if readyAtStr == "" {
			// First time both conditions are met, record it
			readyAt = now
			if err := r.setStepAnnotation(ctx, &rollout, currentStepIndex, internalAnnotationStepReadyAtPrefix, readyAt.Format(time.RFC3339)); err != nil {
				return ctrl.Result{}, err
			}
			log.Info("Step ready for approval", "step", currentStepIndex, "readyAt", readyAt)
			// Refetch after update
			if err := r.Get(ctx, req.NamespacedName, &rollout); err != nil {
				return ctrl.Result{}, err
			}
		} else {
			// We've been ready before, use stored timestamp
			var err error
			readyAt, err = time.Parse(time.RFC3339, readyAtStr)
			if err != nil {
				log.Error(err, "invalid ready-at timestamp, resetting", "step", currentStepIndex)
				readyAt = now
				if err := r.setStepAnnotation(ctx, &rollout, currentStepIndex, internalAnnotationStepReadyAtPrefix, readyAt.Format(time.RFC3339)); err != nil {
					return ctrl.Result{}, err
				}
				return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
			}
		}
	} else {
		// Not ready yet
		if readyAtStr != "" {
			log.Info("Step no longer ready, clearing readyAt annotation", "step", currentStepIndex)
			readyAtKey := fmt.Sprintf(internalAnnotationStepReadyAtPrefix, currentStepIndex)
			if rollout.Annotations != nil {
				if _, exists := rollout.Annotations[readyAtKey]; exists {
					delete(rollout.Annotations, readyAtKey)
					if err := r.Update(ctx, &rollout); err != nil {
						log.Error(err, "failed to clear readyAt annotation")
					} else {
						// Refetch rollout after cleanup
						if err := r.Get(ctx, req.NamespacedName, &rollout); err != nil {
							return ctrl.Result{}, err
						}
					}
				}
			}
		}

		if !isStepPaused {
			log.Info("Waiting for step to pause", "step", currentStepIndex)
		} else if bakeFailed {
			log.Info("Blocking canary progression: kuberik rollout bake failed", "step", currentStepIndex)
		} else if !allPassed {
			log.Info("Waiting for all tests to pass", "step", currentStepIndex)
		}
	}

	// Set Stalled at END based on current failure state
	// Note: Clearing happens at TOP when external changes detected
	// KuberikBakeHealthy is updated in each branch alongside Stalled so both
	// conditions land in a single Status().Update() call.
	log.V(1).Info("Stalled condition decision point", "bakeFailed", bakeFailed, "anyFailedTests", anyFailedTests, "stepIsReady", stepIsReady, "deadlineExceeded", now.After(deadline))
	bakeHealthModified := r.syncBakeHealthCondition(&rollout, bakeFailed, bakeMessage)
	if anyFailedTests {
		log.Info("Tests failed for step, setting Stalled condition", "step", currentStepIndex)
		message := fmt.Sprintf("Rollout tests failed for current step (test %s, step %d)", failedTestName, currentStepIndex)
		stalledModified, err := r.setStalledCondition(ctx, &rollout, currentStepIndex, reasonRolloutTestFailed, message, nil)
		if err != nil {
			log.Error(err, "failed to set Stalled condition (annotation cleanup)")
			return ctrl.Result{}, err
		}
		if stalledModified || bakeHealthModified {
			if err := r.Status().Update(ctx, &rollout); err != nil {
				log.Error(err, "failed to set Stalled condition for failed tests")
				return ctrl.Result{RequeueAfter: 5 * time.Second}, err
			}
		}
	} else if !stepIsReady && !bakeFailed && now.After(deadline) {
		log.Info("Step ready-timeout exceeded, keeping paused", "step", currentStepIndex, "deadline", deadline)
		message := fmt.Sprintf("Step %d step-ready-timeout (%v) exceeded at %v for canary %s. Rollout is paused and requires manual intervention.", currentStepIndex, readyTimeout, deadline.Format(time.RFC3339), currentRevision)
		stalledModified, err := r.setStalledCondition(ctx, &rollout, currentStepIndex, "StepReadyTimeoutExceeded", message, nil)
		if err != nil {
			log.Error(err, "failed to set Stalled condition (annotation cleanup)")
			return ctrl.Result{}, err
		}
		if stalledModified || bakeHealthModified {
			if err := r.Status().Update(ctx, &rollout); err != nil {
				log.Error(err, "failed to set Stalled condition")
				return ctrl.Result{RequeueAfter: 5 * time.Second}, err
			}
		}
	} else {
		// We are not stalled (no test failure, no timeout)
		// Clear any existing Stalled condition to enable recovery
		stalledCleared := r.clearStalledCondition(&rollout)
		if stalledCleared {
			log.Info("Clearing Stalled condition - rollout is healthy")
		}
		if stalledCleared || bakeHealthModified {
			if err := r.Status().Update(ctx, &rollout); err != nil {
				log.Error(err, "failed to update Stalled/BakeHealthy conditions")
				return ctrl.Result{RequeueAfter: 5 * time.Second}, err
			}
		}
	}

	// Determine Result
	if anyFailed {
		return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}

	if !stepIsReady {
		// Check for timeout again soon
		return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
	}

	// Step is ready, wait for bake-time
	// Clear Stalled condition handled above in consolidated logic

	// Check if step-bake-time has elapsed since step became ready
	if bakeTime > 0 {
		timeSinceReady := now.Sub(readyAt)
		if timeSinceReady < bakeTime {
			remaining := bakeTime - timeSinceReady
			log.Info("Step ready, waiting for step-bake-time",
				"step", currentStepIndex,
				"timeSinceReady", timeSinceReady,
				"remaining", remaining)
			return ctrl.Result{RequeueAfter: remaining}, nil
		}
	}

	// All conditions met, unpause the step
	log.Info("Auto-approving step, unpausing rollout", "step", currentStepIndex)
	if err := r.unpauseStep(ctx, &rollout, currentStepIndex); err != nil {
		return ctrl.Result{}, err
	}

	// Clean up internal annotation for this step
	if err := r.cleanupStepAnnotations(ctx, &rollout, currentStepIndex); err != nil {
		log.Error(err, "failed to cleanup step annotations", "step", currentStepIndex)
		// Non-fatal, continue
	}

	return ctrl.Result{}, nil
}

// getStepAnnotation retrieves an annotation value for a specific step
func (r *RolloutStepGateReconciler) getStepAnnotation(rollout *kruiserolloutv1beta1.Rollout, stepIndex int32, prefix string) string {
	key := fmt.Sprintf(prefix, stepIndex)
	if rollout.Annotations == nil {
		return ""
	}
	return rollout.Annotations[key]
}

// setStepAnnotation sets an annotation value for a specific step
func (r *RolloutStepGateReconciler) setStepAnnotation(ctx context.Context, rollout *kruiserolloutv1beta1.Rollout, stepIndex int32, prefix string, value string) error {
	key := fmt.Sprintf(prefix, stepIndex)
	if rollout.Annotations == nil {
		rollout.Annotations = make(map[string]string)
	}
	rollout.Annotations[key] = value
	return r.Update(ctx, rollout)
}

// isStepPaused checks if the step is in a paused state
func (r *RolloutStepGateReconciler) isStepPaused(rollout *kruiserolloutv1beta1.Rollout) bool {
	if rollout.Status.CanaryStatus == nil {
		return false
	}
	// Check if currentStepState indicates paused state
	// Common values: "StepPaused", "Paused", etc.
	state := rollout.Status.CanaryStatus.CurrentStepState
	return state == kruiserolloutv1beta1.CanaryStepStatePaused || state == "Paused"
}

// cleanupStepAnnotations removes internal annotations for a step
func (r *RolloutStepGateReconciler) cleanupStepAnnotations(ctx context.Context, rollout *kruiserolloutv1beta1.Rollout, stepIndex int32) error {
	if rollout.Annotations == nil {
		return nil
	}

	updated := false
	readyAtKey := fmt.Sprintf(internalAnnotationStepReadyAtPrefix, stepIndex)
	if _, exists := rollout.Annotations[readyAtKey]; exists {
		delete(rollout.Annotations, readyAtKey)
		updated = true
	}

	startedAtKey := fmt.Sprintf(internalAnnotationStepStartedAtPrefix, stepIndex)
	if _, exists := rollout.Annotations[startedAtKey]; exists {
		delete(rollout.Annotations, startedAtKey)
		updated = true
	}

	if updated {
		return r.Update(ctx, rollout)
	}

	return nil
}

// cleanupStepAnnotationsForOtherSteps removes internal annotations for all steps except the current one
func (r *RolloutStepGateReconciler) cleanupStepAnnotationsForOtherSteps(ctx context.Context, rollout *kruiserolloutv1beta1.Rollout, currentStepIndex int32) error {
	if rollout.Annotations == nil {
		return nil
	}

	updated := false
	prefixes := []string{
		internalAnnotationStepStartedAtPrefix,
		internalAnnotationStepReadyAtPrefix,
		internalAnnotationStepLastRevisionPrefix,
	}

	// Iterate through a reasonable range of step indices to find and remove annotations for other steps
	// Most rollouts won't have more than 100 steps, but we'll check up to 1000 to be safe
	for stepIndex := int32(1); stepIndex <= 1000; stepIndex++ {
		if stepIndex == currentStepIndex {
			continue
		}

		for _, prefix := range prefixes {
			key := fmt.Sprintf(prefix, stepIndex)
			if _, exists := rollout.Annotations[key]; exists {
				delete(rollout.Annotations, key)
				updated = true
			}
		}
	}

	if updated {
		return r.Update(ctx, rollout)
	}

	return nil
}

// unpauseStep removes the pause from the step
func (r *RolloutStepGateReconciler) unpauseStep(ctx context.Context, rollout *kruiserolloutv1beta1.Rollout, stepIndex int32) error {
	if rollout.Spec.Strategy.Canary == nil {
		return nil
	}

	steps := rollout.Spec.Strategy.Canary.Steps
	if int(stepIndex) > len(steps) {
		return nil
	}

	stepIdx := int(stepIndex) - 1 // Convert to 0-based index
	step := &steps[stepIdx]

	// Remove pause by setting duration to 0
	zero := int32(0)
	step.Pause.Duration = &zero

	return r.Update(ctx, rollout)
}

// getRolloutTestsForStep retrieves all RolloutTests for a specific rollout and step
func (r *RolloutStepGateReconciler) getRolloutTestsForStep(ctx context.Context, namespace, rolloutName string, stepIndex int32) ([]rolloutv1alpha1.RolloutTest, error) {
	var tests rolloutv1alpha1.RolloutTestList
	if err := r.List(ctx, &tests, client.InNamespace(namespace)); err != nil {
		return nil, err
	}

	var result []rolloutv1alpha1.RolloutTest
	for _, test := range tests.Items {
		if test.Spec.RolloutName == rolloutName && test.Spec.StepIndex == stepIndex {
			result = append(result, test)
		}
	}

	return result, nil
}

// evaluateTests checks the status of all tests.
// Returns: (allPassed, anyFailed, failedTestName)
// When retryCutoff is non-nil, a Failed/Cancelled test whose Failed condition
// transitioned before the cutoff is treated as still in progress. This prevents
// RolloutStepGate from re-stalling on stale pre-retry failures during the brief
// window between the retry request and the eventual RolloutTest reset.
func (r *RolloutStepGateReconciler) evaluateTests(tests []rolloutv1alpha1.RolloutTest, retryCutoff *metav1.Time) (bool, bool, string) {
	if len(tests) == 0 {
		// No tests means we can't approve yet - wait for tests to be created
		return false, false, ""
	}

	allPassed := true
	anyFailed := false
	failedTestName := ""
	anyInProgress := false

	for _, test := range tests {
		// Only check Phase - it's the single source of truth
		// This avoids race conditions with partial condition updates
		switch test.Status.Phase {
		case rolloutv1alpha1.RolloutTestPhaseFailed, rolloutv1alpha1.RolloutTestPhaseCancelled:
			if isStaleFailedTest(&test, retryCutoff) {
				// Failure predates the retry; wait for the eventual reset.
				anyInProgress = true
				allPassed = false
				continue
			}
			// Failed or Cancelled = test failed
			anyFailed = true
			allPassed = false
			if failedTestName == "" {
				failedTestName = test.Name
			}
		case rolloutv1alpha1.RolloutTestPhaseSucceeded, rolloutv1alpha1.RolloutTestPhaseSkipped:
			// Test passed (Skipped counts as passing — user intentionally bypassed it).
		default:
			// Running, Pending, WaitingForStep, or empty = still in progress
			anyInProgress = true
			allPassed = false
		}
	}

	// If any failed, return immediately
	if anyFailed {
		return false, true, failedTestName
	}

	// If all passed and none in progress, all passed
	if allPassed && !anyInProgress {
		return true, false, ""
	}

	// Otherwise, still waiting
	return false, false, ""
}

// extractCanaryRevisionFromMessage extracts the canary revision from the Stalled condition message
// Message format: "Step X step-ready-timeout (...) exceeded at ... for canary REVISION. ..."
func (r *RolloutStepGateReconciler) extractCanaryRevisionFromMessage(message string) string {
	// Look for "for canary " followed by the revision
	prefix := "for canary "
	prefixIdx := -1
	for i := 0; i <= len(message)-len(prefix); i++ {
		if message[i:i+len(prefix)] == prefix {
			prefixIdx = i + len(prefix)
			break
		}
	}
	if prefixIdx == -1 || prefixIdx >= len(message) {
		return ""
	}

	// Extract revision until we hit a period or space
	end := prefixIdx
	for end < len(message) && message[end] != '.' && message[end] != ' ' {
		end++
	}

	if end > prefixIdx {
		return message[prefixIdx:end]
	}
	return ""
}

// clearStalledCondition clears the Stalled condition.
// Returns true if the condition was modified, false otherwise.
func (r *RolloutStepGateReconciler) clearStalledCondition(rollout *kruiserolloutv1beta1.Rollout) bool {
	if rollout.Status.Conditions == nil {
		return false
	}

	// Check if Stalled condition exists and is True
	stalledExists := false
	for _, condition := range rollout.Status.Conditions {
		if condition.Type == kruiserolloutv1beta1.RolloutConditionType("Stalled") &&
			condition.Status == corev1.ConditionTrue {
			stalledExists = true
			break
		}
	}

	if !stalledExists {
		return false
	}

	clearStalledConditionIn(rollout)
	return true
}

// clearStalledConditionIn sets the Stalled condition to False.
func clearStalledConditionIn(rollout *kruiserolloutv1beta1.Rollout) {
	now := metav1.Now()
	for i := range rollout.Status.Conditions {
		if rollout.Status.Conditions[i].Type == kruiserolloutv1beta1.RolloutConditionType("Stalled") {
			rollout.Status.Conditions[i].Status = corev1.ConditionFalse
			rollout.Status.Conditions[i].Reason = "WithinDeadline"
			rollout.Status.Conditions[i].Message = "Step is within step-ready-timeout deadline"
			rollout.Status.Conditions[i].LastTransitionTime = now
			rollout.Status.Conditions[i].LastUpdateTime = now
			break
		}
	}
}

// syncBakeHealthCondition updates the KuberikBakeHealthy condition in-memory.
// When failed=true, sets Status=False with the provided message.
// When failed=false, sets Status=True (healthy/absent-by-default is not used here
// so monitors always see a definitive value).
// Returns true if the condition was modified and a status update is needed.
func (r *RolloutStepGateReconciler) syncBakeHealthCondition(rollout *kruiserolloutv1beta1.Rollout, failed bool, message string) bool {
	now := metav1.Now()
	status := corev1.ConditionTrue
	reason := "BakeHealthy"
	msg := "Kuberik Rollout bake is healthy"
	if failed {
		status = corev1.ConditionFalse
		reason = "BakeFailed"
		msg = message
	}
	for i := range rollout.Status.Conditions {
		if rollout.Status.Conditions[i].Type == kuberikBakeHealthyConditionType {
			if rollout.Status.Conditions[i].Status == status &&
				rollout.Status.Conditions[i].Message == msg {
				return false
			}
			rollout.Status.Conditions[i].Status = status
			rollout.Status.Conditions[i].Reason = reason
			rollout.Status.Conditions[i].Message = msg
			rollout.Status.Conditions[i].LastTransitionTime = now
			rollout.Status.Conditions[i].LastUpdateTime = now
			return true
		}
	}
	rollout.Status.Conditions = append(rollout.Status.Conditions, kruiserolloutv1beta1.RolloutCondition{
		Type:               kuberikBakeHealthyConditionType,
		Status:             status,
		Reason:             reason,
		Message:            msg,
		LastTransitionTime: now,
		LastUpdateTime:     now,
	})
	return true
}

// getKuberikRetryCutoff returns the linked kuberik Rollout, its LastRetryTimestamp,
// and the retry mode (read from the rollouttest.kuberik.com/retry-mode annotation).
// cutoff is nil when no retry has been recorded. mode defaults to "retry" when the
// annotation is absent or unrecognized. The kuberik Rollout pointer is returned so
// the caller can clear the mode annotation after acting on a fresh retry.
func (r *RolloutStepGateReconciler) getKuberikRetryCutoff(ctx context.Context, rollout *kruiserolloutv1beta1.Rollout) (kuberikRollout *kuberikrolloutv1alpha1.Rollout, cutoff *metav1.Time, mode string, err error) {
	return lookupKuberikRetryContext(ctx, r.Client, rollout, r.findKuberikRolloutForKustomization)
}

// kuberikResolverFn is the Kustomization → kuberik Rollout resolver. The
// RolloutStepGate reconciler already has this logic (iterates annotations,
// falls back to OCIRepository references); we accept it as a parameter so the
// RolloutTest reconciler can reuse the same resolution by sharing the Kuberik
// Rollout lookup via this package-level helper.
type kuberikResolverFn func(ctx context.Context, kustomization *kustomizev1.Kustomization) (*kuberikrolloutv1alpha1.Rollout, error)

// findKuberikRollout resolves the kuberik Rollout associated with the given
// Kruise Rollout via its Kustomization, taking the Client and resolver as
// parameters so multiple reconcilers can share it. Returns (nil, nil) when the
// linkage is missing — this is a normal, non-error outcome.
func findKuberikRollout(ctx context.Context, c client.Client, rollout *kruiserolloutv1beta1.Rollout, resolve kuberikResolverFn) (*kuberikrolloutv1alpha1.Rollout, error) {
	kustomizeName := rollout.Annotations["kustomize.toolkit.fluxcd.io/name"]
	if kustomizeName == "" {
		kustomizeName = rollout.Labels["kustomize.toolkit.fluxcd.io/name"]
	}
	kustomizeNamespace := rollout.Annotations["kustomize.toolkit.fluxcd.io/namespace"]
	if kustomizeNamespace == "" {
		kustomizeNamespace = rollout.Labels["kustomize.toolkit.fluxcd.io/namespace"]
	}
	if kustomizeName == "" || kustomizeNamespace == "" {
		return nil, nil
	}
	var kustomization kustomizev1.Kustomization
	if err := c.Get(ctx, types.NamespacedName{Name: kustomizeName, Namespace: kustomizeNamespace}, &kustomization); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return resolve(ctx, &kustomization)
}

// lookupKuberikRetryContext reads the linked kuberik Rollout's latest history
// entry for LastRetryTimestamp, and reads the retry mode from the
// rollouttest.kuberik.com/retry-mode annotation on the kuberik Rollout. Returned
// cutoff is nil when no retry has been recorded; mode defaults to RetryModeRetry
// when the annotation is absent or unrecognized.
//
// The kuberik Rollout pointer is returned so callers acting on a fresh retry can
// clear the mode annotation via clearKuberikRetryModeAnnotation.
func lookupKuberikRetryContext(ctx context.Context, c client.Client, rollout *kruiserolloutv1beta1.Rollout, resolve kuberikResolverFn) (*kuberikrolloutv1alpha1.Rollout, *metav1.Time, string, error) {
	kuberikRollout, err := findKuberikRollout(ctx, c, rollout, resolve)
	if err != nil || kuberikRollout == nil {
		return nil, nil, "", err
	}
	var cutoff *metav1.Time
	if len(kuberikRollout.Status.History) > 0 {
		cutoff = kuberikRollout.Status.History[0].LastRetryTimestamp
	}
	return kuberikRollout, cutoff, retryModeFromAnnotation(kuberikRollout), nil
}

// retryModeFromAnnotation reads the retry-mode annotation on the kuberik Rollout
// and normalizes it. Anything other than "skip" defaults to "retry".
func retryModeFromAnnotation(rollout *kuberikrolloutv1alpha1.Rollout) string {
	if v, ok := rollout.Annotations[rolloutv1alpha1.RetryModeAnnotation]; ok && v == rolloutv1alpha1.RetryModeSkip {
		return rolloutv1alpha1.RetryModeSkip
	}
	return rolloutv1alpha1.RetryModeRetry
}

// clearKuberikRetryModeAnnotation removes rollouttest.kuberik.com/retry-mode from the
// kuberik Rollout via JSON patch. The patch is targeted (single op, single path) so
// concurrent updates to other fields (e.g. LastRetryTimestamp by the rollout controller)
// are not at risk of being overwritten the way a MergeFrom diff could be.
//
// Idempotent against the in-memory copy: returns nil when the annotation is absent.
func clearKuberikRetryModeAnnotation(ctx context.Context, c client.Client, rollout *kuberikrolloutv1alpha1.Rollout) error {
	if _, has := rollout.Annotations[rolloutv1alpha1.RetryModeAnnotation]; !has {
		return nil
	}
	// JSON Pointer escape: ~ → ~0, then / → ~1 (order matters to avoid double-escape).
	escaped := strings.ReplaceAll(rolloutv1alpha1.RetryModeAnnotation, "~", "~0")
	escaped = strings.ReplaceAll(escaped, "/", "~1")
	patch := []byte(fmt.Sprintf(`[{"op":"remove","path":"/metadata/annotations/%s"}]`, escaped))
	return c.Patch(ctx, rollout, client.RawPatch(types.JSONPatchType, patch))
}

// stalledBefore reports whether the Kruise Rollout currently has a Stalled=True
// condition whose LastTransitionTime is strictly before the given cutoff. This
// is the signal that a retry postdates the stall and we should unwind it.
func (r *RolloutStepGateReconciler) stalledBefore(rollout *kruiserolloutv1beta1.Rollout, cutoff *metav1.Time) bool {
	return stalledBefore(rollout, cutoff)
}

// stalledBefore is the same check as the method above, exposed at package level so
// the RolloutTest reconciler can apply the same stale-Stalled guard without
// duplicating the condition-scanning logic.
func stalledBefore(rollout *kruiserolloutv1beta1.Rollout, cutoff *metav1.Time) bool {
	if cutoff == nil {
		return false
	}
	for _, c := range rollout.Status.Conditions {
		if c.Type == kruiserolloutv1beta1.RolloutConditionType("Stalled") && c.Status == corev1.ConditionTrue {
			// Use <= (not strict <): a stall that happened in the same wall-clock
			// second as the retry is still a pre-retry stall — the user is retrying
			// to escape from that state.
			return !cutoff.Time.Before(c.LastTransitionTime.Time)
		}
	}
	return false
}

// resetStepDeadlineForRetry writes the step-started-at annotation to retryCutoff
// and clears step-ready-at so the step-ready-timeout window restarts after a
// retry. Called on every reconcile while a retryCutoff is recorded; no-op once
// step-started-at already matches retryCutoff. ready-at is cleared only on the
// transition (i.e. when we actually move step-started-at) — clearing it after
// that would clobber a legitimate ready-at that the post-retry flow set when
// the step finally cleared its tests, restarting the bake timer in a loop.
func (r *RolloutStepGateReconciler) resetStepDeadlineForRetry(ctx context.Context, rollout *kruiserolloutv1beta1.Rollout, stepIndex int32, retryCutoff *metav1.Time) error {
	if retryCutoff == nil {
		return nil
	}
	if rollout.Annotations == nil {
		rollout.Annotations = make(map[string]string)
	}
	startedAtKey := fmt.Sprintf(internalAnnotationStepStartedAtPrefix, stepIndex)
	readyAtKey := fmt.Sprintf(internalAnnotationStepReadyAtPrefix, stepIndex)
	desired := retryCutoff.Format(time.RFC3339)
	if rollout.Annotations[startedAtKey] == desired {
		return nil
	}
	rollout.Annotations[startedAtKey] = desired
	delete(rollout.Annotations, readyAtKey)
	return r.Update(ctx, rollout)
}

// resetFailedTestsForStep handles stale-failed RolloutTests for the given step.
// Behavior depends on retryMode:
//
//	"skip": mark the test as Skipped (treated as passing).
//	otherwise (retry): reset phase to WaitingForStep so a fresh job is created on
//	        next reconcile.
//
// Both modes delete the owned Job: keeping a stale Job around allows
// RolloutTestReconciler.updateStatus to later overwrite our Phase patch with a
// phase derived from the Job's state (e.g. Skipped → Failed when the old job's
// retries finally exhaust). The previous-attempt's outcome is already captured
// on Kubernetes Events and the Kuberik Rollout history — we don't need the Job
// object itself as an audit trail.
//
// Tests that are Succeeded, or failed after the cutoff (fresh failures), are
// left untouched regardless of mode.
func (r *RolloutStepGateReconciler) resetFailedTestsForStep(ctx context.Context, namespace, rolloutName string, stepIndex int32, retryCutoff *metav1.Time, retryMode string) error {
	log := logf.FromContext(ctx)
	tests, err := r.getRolloutTestsForStep(ctx, namespace, rolloutName, stepIndex)
	if err != nil {
		return err
	}
	skipMode := retryMode == rolloutv1alpha1.RetryModeSkip
	for i := range tests {
		test := &tests[i]
		if !isStaleFailedTest(test, retryCutoff) {
			continue
		}

		// Delete the owned Job in both modes. In retry mode a fresh Job needs
		// to be created; in skip mode the old Job's status would otherwise be
		// re-synced onto the RolloutTest by updateStatus, clobbering Skipped.
		var jobs batchv1.JobList
		if err := r.List(ctx, &jobs, client.InNamespace(namespace), client.MatchingLabels{rolloutTestJobLabel: test.Name}); err != nil {
			return err
		}
		for j := range jobs.Items {
			if err := r.Delete(ctx, &jobs.Items[j], client.PropagationPolicy(metav1.DeletePropagationBackground)); err != nil && !apierrors.IsNotFound(err) {
				return err
			}
		}

		if skipMode {
			test.Status.Phase = rolloutv1alpha1.RolloutTestPhaseSkipped
			test.Status.JobName = ""
			now := metav1.Now()
			msg := "Test skipped via retry annotation (mode=skip)"
			meta.SetStatusCondition(&test.Status.Conditions, metav1.Condition{
				Type:               rolloutv1alpha1.RolloutTestConditionReady,
				Status:             metav1.ConditionTrue,
				ObservedGeneration: test.Generation,
				Reason:             reasonTestSkipped,
				Message:            msg,
				LastTransitionTime: now,
			})
			meta.SetStatusCondition(&test.Status.Conditions, metav1.Condition{
				Type:               rolloutv1alpha1.RolloutTestConditionFailed,
				Status:             metav1.ConditionFalse,
				ObservedGeneration: test.Generation,
				Reason:             reasonTestSkipped,
				Message:            msg,
				LastTransitionTime: now,
			})
			meta.SetStatusCondition(&test.Status.Conditions, metav1.Condition{
				Type:               rolloutv1alpha1.RolloutTestConditionStalled,
				Status:             metav1.ConditionFalse,
				ObservedGeneration: test.Generation,
				Reason:             reasonTestSkipped,
				Message:            msg,
				LastTransitionTime: now,
			})
			if err := r.Status().Update(ctx, test); err != nil && !apierrors.IsNotFound(err) {
				return err
			}
			log.Info("Marked stale RolloutTest as Skipped", "test", test.Name, "step", stepIndex)
			continue
		}

		test.Status.Phase = rolloutv1alpha1.RolloutTestPhaseWaitingForStep
		test.Status.JobName = ""
		test.Status.RetryCount = 0
		test.Status.ActivePods = 0
		test.Status.SucceededPods = 0
		test.Status.FailedPods = 0
		test.Status.ObservedCanaryRevision = ""
		test.Status.Conditions = nil
		if err := r.Status().Update(ctx, test); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
		log.Info("Reset stale RolloutTest for retry", "test", test.Name, "step", stepIndex)
	}
	return nil
}

// isStaleFailedTest returns true when the test is in Failed/Cancelled phase and
// its Failed condition (or Ready condition as a fallback) transitioned strictly
// before retryCutoff. When retryCutoff is nil, no failure is considered stale.
func isStaleFailedTest(test *rolloutv1alpha1.RolloutTest, retryCutoff *metav1.Time) bool {
	if retryCutoff == nil {
		return false
	}
	if test.Status.Phase != rolloutv1alpha1.RolloutTestPhaseFailed &&
		test.Status.Phase != rolloutv1alpha1.RolloutTestPhaseCancelled {
		return false
	}
	cond := meta.FindStatusCondition(test.Status.Conditions, rolloutv1alpha1.RolloutTestConditionFailed)
	if cond == nil {
		cond = meta.FindStatusCondition(test.Status.Conditions, rolloutv1alpha1.RolloutTestConditionReady)
	}
	if cond == nil {
		// No condition to anchor transition time; be conservative and treat
		// as fresh so we don't silently drop a real failure.
		return false
	}
	// Use <= (not strict <): a failure in the same wall-clock second as the
	// retry cutoff is still a pre-retry failure — the user is retrying to
	// escape from that state. Strict Before caused retries to be no-ops when
	// failure and retry timestamps fell in the same second.
	return !retryCutoff.Time.Before(cond.LastTransitionTime.Time)
}

// getBakeFailureStatus checks if the rollout was deployed by kustomize and if the
// associated kuberik Rollout has a failed bake status in its latest history entry.
// Returns (failed, message, error)
func (r *RolloutStepGateReconciler) getBakeFailureStatus(ctx context.Context, rollout *kruiserolloutv1beta1.Rollout) (bool, string, error) {
	// Check if rollout has kustomize labels or annotations
	kustomizeName := rollout.Annotations["kustomize.toolkit.fluxcd.io/name"]
	if kustomizeName == "" {
		kustomizeName = rollout.Labels["kustomize.toolkit.fluxcd.io/name"]
	}
	kustomizeNamespace := rollout.Annotations["kustomize.toolkit.fluxcd.io/namespace"]
	if kustomizeNamespace == "" {
		kustomizeNamespace = rollout.Labels["kustomize.toolkit.fluxcd.io/namespace"]
	}

	if kustomizeName == "" || kustomizeNamespace == "" {
		// Not deployed by kustomize, skip
		return false, "", nil
	}

	// Get the Kustomization resource
	var kustomization kustomizev1.Kustomization
	if err := r.Get(ctx, types.NamespacedName{
		Name:      kustomizeName,
		Namespace: kustomizeNamespace,
	}, &kustomization); err != nil {
		if client.IgnoreNotFound(err) == nil {
			// Kustomization not found, skip
			return false, "", nil
		}
		return false, "", fmt.Errorf("failed to get Kustomization %s/%s: %w", kustomizeNamespace, kustomizeName, err)
	}

	// Find the kuberik Rollout that references this Kustomization
	kuberikRollout, err := r.findKuberikRolloutForKustomization(ctx, &kustomization)
	if err != nil {
		return false, "", fmt.Errorf("failed to find kuberik Rollout for Kustomization: %w", err)
	}
	if kuberikRollout == nil {
		// No kuberik Rollout found, skip
		return false, "", nil
	}

	// Check if the latest history entry has failed bake status
	if len(kuberikRollout.Status.History) == 0 {
		return false, "", nil
	}

	// Check if we can match specific version
	currentVersion := rollout.Annotations["version"]
	var relevantEntry *kuberikrolloutv1alpha1.DeploymentHistoryEntry

	if currentVersion != "" {
		for i := range kuberikRollout.Status.History {
			entry := &kuberikRollout.Status.History[i]
			if entry.Version.Tag == currentVersion {
				relevantEntry = entry
				break
			}
		}
		// If version is specified but not found in history, assume it's not deployed yet
		// Do NOT check History[0] in this case as it might be an old failed version
		if relevantEntry == nil {
			return false, "", nil
		}
	} else if len(kuberikRollout.Status.History) > 0 {
		// Fallback to latest entry if no version specified
		relevantEntry = &kuberikRollout.Status.History[0]
	}

	if relevantEntry != nil && relevantEntry.BakeStatus != nil && *relevantEntry.BakeStatus == kuberikrolloutv1alpha1.BakeStatusFailed {
		// Entry has failed bake status
		log := logf.FromContext(ctx)
		log.Info("Kuberik Rollout has failed bake status",
			"kuberikRollout", kuberikRollout.Name,
			"kuberikRolloutNamespace", kuberikRollout.Namespace,
			"bakeStatus", *relevantEntry.BakeStatus,
			"version", relevantEntry.Version.Tag)

		// Construct message
		currentRevision := rollout.Status.CanaryStatus.CanaryRevision
		message := fmt.Sprintf("Kuberik Rollout %s/%s has failed bake status in deployment of version %s. Rollout is paused and requires manual intervention.", kuberikRollout.Namespace, kuberikRollout.Name, relevantEntry.Version.Tag)
		if currentRevision != "" {
			message = fmt.Sprintf("Kuberik Rollout %s/%s has failed bake status in latest deployment for canary %s (version %s). Rollout is paused and requires manual intervention.", kuberikRollout.Namespace, kuberikRollout.Name, currentRevision, relevantEntry.Version.Tag)
		}
		return true, message, nil
	}

	return false, "", nil
}

// findKuberikRolloutForKustomization finds the kuberik Rollout that references the given Kustomization.
func (r *RolloutStepGateReconciler) findKuberikRolloutForKustomization(ctx context.Context, kustomization *kustomizev1.Kustomization) (*kuberikrolloutv1alpha1.Rollout, error) {
	return findKuberikRolloutForKustomization(ctx, r.Client, kustomization)
}

// findKuberikRolloutForKustomization resolves the kuberik Rollout associated with
// the given Kustomization. It checks, in order:
//  1. Kustomization annotations for rollout references (rollout.kuberik.com/substitute.*.from).
//  2. The OCIRepository that the Kustomization references (rollout.kuberik.com/name or other
//     rollout.kuberik.com/* annotations).
//
// Returns (nil, nil) when the linkage is missing — a normal, non-error outcome.
func findKuberikRolloutForKustomization(ctx context.Context, c client.Client, kustomization *kustomizev1.Kustomization) (*kuberikrolloutv1alpha1.Rollout, error) {
	log := logf.FromContext(ctx)

	if kustomization.Annotations != nil {
		for key, value := range kustomization.Annotations {
			if strings.HasPrefix(key, "rollout.kuberik.com/substitute.") && strings.HasSuffix(key, ".from") {
				rolloutName := value
				var rollout kuberikrolloutv1alpha1.Rollout
				err := c.Get(ctx, types.NamespacedName{
					Name:      rolloutName,
					Namespace: kustomization.Namespace,
				}, &rollout)
				if err == nil {
					log.V(5).Info("Found kuberik Rollout via Kustomization annotation",
						"rollout", rolloutName,
						"namespace", kustomization.Namespace)
					return &rollout, nil
				}
				log.V(5).Info("Failed to get kuberik Rollout via Kustomization annotation, will try OCIRepository",
					"rollout", rolloutName,
					"namespace", kustomization.Namespace,
					"error", err)
			}
		}
	}

	if kustomization.Spec.SourceRef.Kind == "OCIRepository" {
		ociRepoName := kustomization.Spec.SourceRef.Name
		ociRepoNamespace := kustomization.Namespace
		if kustomization.Spec.SourceRef.Namespace != "" {
			ociRepoNamespace = kustomization.Spec.SourceRef.Namespace
		}

		var ociRepo sourcev1.OCIRepository
		if err := c.Get(ctx, types.NamespacedName{
			Name:      ociRepoName,
			Namespace: ociRepoNamespace,
		}, &ociRepo); err != nil {
			if client.IgnoreNotFound(err) == nil {
				return nil, nil
			}
			return nil, fmt.Errorf("failed to get OCIRepository %s/%s: %w", ociRepoNamespace, ociRepoName, err)
		}

		if ociRepo.Annotations != nil {
			if rolloutName, exists := ociRepo.Annotations["rollout.kuberik.com/name"]; exists {
				rolloutNamespace := ociRepoNamespace
				if ns, exists := ociRepo.Annotations["rollout.kuberik.com/namespace"]; exists {
					rolloutNamespace = ns
				}
				var rollout kuberikrolloutv1alpha1.Rollout
				if err := c.Get(ctx, types.NamespacedName{
					Name:      rolloutName,
					Namespace: rolloutNamespace,
				}, &rollout); err == nil {
					log.V(5).Info("Found kuberik Rollout via OCIRepository annotation",
						"rollout", rolloutName,
						"namespace", rolloutNamespace)
					return &rollout, nil
				}
			}
			for key, value := range ociRepo.Annotations {
				if strings.HasPrefix(key, "rollout.kuberik.com/") && key != "rollout.kuberik.com/namespace" {
					rolloutName := value
					var rollout kuberikrolloutv1alpha1.Rollout
					if err := c.Get(ctx, types.NamespacedName{
						Name:      rolloutName,
						Namespace: ociRepoNamespace,
					}, &rollout); err == nil {
						log.V(5).Info("Found kuberik Rollout via OCIRepository annotation",
							"rollout", rolloutName,
							"namespace", ociRepoNamespace,
							"annotation", key)
						return &rollout, nil
					}
				}
			}
		}
	}

	return nil, nil
}

// setStalledCondition sets the Stalled condition to True with the given reason and message.
// Returns true if the condition was modified, false otherwise.
// setStalledCondition sets the Stalled condition on the Rollout and clears ready-at annotation
// Returns true if the condition was changed or added
func (r *RolloutStepGateReconciler) setStalledCondition(ctx context.Context, rollout *kruiserolloutv1beta1.Rollout, stepIndex int32, reason, message string, at *metav1.Time) (bool, error) {
	// First, explicitly clear the ready-at annotation since the rollout is stalled
	readyAtKey := fmt.Sprintf(internalAnnotationStepReadyAtPrefix, stepIndex)
	if _, exists := rollout.Annotations[readyAtKey]; exists {
		delete(rollout.Annotations, readyAtKey)
		// We must update the object metadata on the server
		if err := r.Update(ctx, rollout); err != nil {
			return false, err
		}
		// Note: r.Update refreshes the rollout object, including Status.
		// So we are working with the latest Status from server, which is what we want.
	}

	// Initialize conditions slice if nil
	if rollout.Status.Conditions == nil {
		rollout.Status.Conditions = []kruiserolloutv1beta1.RolloutCondition{}
	}

	now := metav1.Now()
	if at != nil && !at.IsZero() && !at.After(now.Time) {
		// The time of the failure the stall reports, not the time it was noticed: a
		// reader of this condition takes it for the error time.
		now = *at
	}
	modified := false

	// Find and update existing condition or add new one
	found := false
	for i := range rollout.Status.Conditions {
		if rollout.Status.Conditions[i].Type == kruiserolloutv1beta1.RolloutConditionType("Stalled") {
			if rollout.Status.Conditions[i].Status == corev1.ConditionTrue &&
				rollout.Status.Conditions[i].Reason == reason &&
				rollout.Status.Conditions[i].Message == message {
				// Condition already set with same status, reason, and message, no need to update
				return false, nil
			}
			rollout.Status.Conditions[i].Status = corev1.ConditionTrue
			rollout.Status.Conditions[i].Reason = reason
			rollout.Status.Conditions[i].Message = message
			rollout.Status.Conditions[i].LastTransitionTime = now
			rollout.Status.Conditions[i].LastUpdateTime = now
			found = true
			modified = true
			break
		}
	}

	if !found {
		rollout.Status.Conditions = append(rollout.Status.Conditions, kruiserolloutv1beta1.RolloutCondition{
			Type:               kruiserolloutv1beta1.RolloutConditionType("Stalled"),
			Status:             corev1.ConditionTrue,
			Reason:             reason,
			Message:            message,
			LastTransitionTime: now,
			LastUpdateTime:     now,
		})
		modified = true
	}

	return modified, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *RolloutStepGateReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&kruiserolloutv1beta1.Rollout{}).
		Named("rolloutstepgate").
		Watches(
			&rolloutv1alpha1.RolloutTest{},
			handler.EnqueueRequestsFromMapFunc(r.findRolloutsForRolloutTest),
		).
		Watches(
			&kuberikrolloutv1alpha1.Rollout{},
			handler.EnqueueRequestsFromMapFunc(r.findKruiseRolloutsForKuberikRollout),
		).
		// A check appearing, going away or changing labels can change the gate warning;
		// its status writes (every evaluation) are not looked at.
		Watches(
			&kuberikrolloutv1alpha1.HealthCheck{},
			handler.EnqueueRequestsFromMapFunc(r.findKruiseRolloutsForHealthCheck),
			builder.WithPredicates(predicate.Funcs{
				UpdateFunc: func(e event.UpdateEvent) bool {
					return !reflect.DeepEqual(e.ObjectOld.GetLabels(), e.ObjectNew.GetLabels())
				},
			}),
		).
		// A RolloutStepCheck appearing, going away or changing status (its HealthCheck was
		// generated, its step is out of range) decides what gates a step.
		Watches(
			&rolloutv1alpha1.RolloutStepCheck{},
			handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, o client.Object) []reconcile.Request {
				c := o.(*rolloutv1alpha1.RolloutStepCheck)
				return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: c.Namespace, Name: c.Spec.RolloutName}}}
			}),
		).
		Complete(r)
}

// findKruiseRolloutsForHealthCheck enqueues the Kruise Rollouts of the check's
// namespace that carry the step-check annotation or a gate warning.
func (r *RolloutStepGateReconciler) findKruiseRolloutsForHealthCheck(ctx context.Context, o client.Object) []reconcile.Request {
	var list kruiserolloutv1beta1.RolloutList
	if err := r.List(ctx, &list, client.InNamespace(o.GetNamespace())); err != nil {
		return nil
	}
	var out []reconcile.Request
	for _, ro := range list.Items {
		if ro.Name == o.GetLabels()[rolloutv1alpha1.StepCheckRolloutLabel] {
			out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&ro)})
		}
	}
	return out
}

// findRolloutsForRolloutTest finds Rollouts that should be reconciled when a RolloutTest changes
func (r *RolloutStepGateReconciler) findRolloutsForRolloutTest(ctx context.Context, o client.Object) []reconcile.Request {
	test := o.(*rolloutv1alpha1.RolloutTest)

	var rollout kruiserolloutv1beta1.Rollout
	if err := r.Get(ctx, types.NamespacedName{
		Name:      test.Spec.RolloutName,
		Namespace: test.Namespace,
	}, &rollout); err != nil {
		return []reconcile.Request{}
	}

	return []reconcile.Request{
		{
			NamespacedName: types.NamespacedName{
				Name:      rollout.Name,
				Namespace: rollout.Namespace,
			},
		},
	}
}

// findKruiseRolloutsForKuberikRollout finds Kruise Rollouts that should be reconciled when a Kuberik Rollout changes
func (r *RolloutStepGateReconciler) findKruiseRolloutsForKuberikRollout(ctx context.Context, o client.Object) []reconcile.Request {
	log := logf.FromContext(ctx)
	kuberikRollout := o.(*kuberikrolloutv1alpha1.Rollout)

	// List all Kruise Rollouts that might reference this Kuberik Rollout
	var kruiseRollouts kruiserolloutv1beta1.RolloutList
	if err := r.List(ctx, &kruiseRollouts); err != nil {
		log.Error(err, "failed to list Kruise Rollouts")
		return []reconcile.Request{}
	}

	var requests []reconcile.Request

	// Check each Kruise Rollout to see if it references this Kuberik Rollout
	for _, kruiseRollout := range kruiseRollouts.Items {
		// Skip if not deployed by kustomize
		kustomizeName := kruiseRollout.Annotations["kustomize.toolkit.fluxcd.io/name"]
		if kustomizeName == "" {
			kustomizeName = kruiseRollout.Labels["kustomize.toolkit.fluxcd.io/name"]
		}
		kustomizeNamespace := kruiseRollout.Annotations["kustomize.toolkit.fluxcd.io/namespace"]
		if kustomizeNamespace == "" {
			kustomizeNamespace = kruiseRollout.Labels["kustomize.toolkit.fluxcd.io/namespace"]
		}

		if kustomizeName == "" || kustomizeNamespace == "" {
			continue
		}

		// Get the Kustomization
		var kustomization kustomizev1.Kustomization
		if err := r.Get(ctx, types.NamespacedName{
			Name:      kustomizeName,
			Namespace: kustomizeNamespace,
		}, &kustomization); err != nil {
			continue
		}

		// Use existing logic to find the Kuberik Rollout for this Kustomization
		foundKuberikRollout, err := r.findKuberikRolloutForKustomization(ctx, &kustomization)
		if err != nil {
			log.V(5).Info("Error finding Kuberik Rollout for Kustomization",
				"kustomization", kustomizeName,
				"namespace", kustomizeNamespace,
				"error", err)
			continue
		}

		// If this Kustomization references the Kuberik Rollout that changed, queue reconciliation
		if foundKuberikRollout != nil &&
			foundKuberikRollout.Name == kuberikRollout.Name &&
			foundKuberikRollout.Namespace == kuberikRollout.Namespace {
			log.V(5).Info("Queuing Kruise Rollout for reconciliation due to Kuberik Rollout change",
				"kruiseRollout", kruiseRollout.Name,
				"kruiseRolloutNamespace", kruiseRollout.Namespace,
				"kuberikRollout", kuberikRollout.Name,
				"kuberikRolloutNamespace", kuberikRollout.Namespace)
			requests = append(requests, reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      kruiseRollout.Name,
					Namespace: kruiseRollout.Namespace,
				},
			})
		}
	}

	return requests
}

// stalledReasonBakeFailed is the Stalled reason set when a gating check failed.
const stalledReasonBakeFailed = "BakeCheckFailed"

// stalledReasonRolloutFailed is the Stalled reason set when the kuberik Rollout's
// current attempt has failed its bake.
const stalledReasonRolloutFailed = "RolloutFailed"

// stalledReasonInvalidSelector is the Stalled reason set when the kuberik Rollout's
// healthCheckSelector (or its namespaceSelector) cannot be parsed.
const stalledReasonInvalidSelector = "InvalidHealthCheckSelector"

// batchIDLabel is the label Kruise puts on the pods of a canary batch (the step
// they came in with). A pod check whose selector names it gates only that step.
const batchIDLabel = "rollouts.kruise.io/rollout-batch-id"

// bakePercentAnnotation latches spec.patches.bakePercent for a canary revision:
// "<revision>@<percent>", percent 0 meaning the release is not a patch (or the
// Rollout has no percent). It is read once, when the revision is first seen, so
// a spec change or a later history entry cannot change a canary in flight.
const bakePercentAnnotation = "internal.rollout.kuberik.io/bake-percent"

// unconfiguredStepPoll is how often a paused step with nothing configured to continue it is
// looked at again.
const unconfiguredStepPoll = 30 * time.Second

// reconcileFromChecks is the step gate when a kuberik Rollout manages the Kruise
// Rollout. It keeps no bake state of its own: the health history is in the checks'
// status and pkg/bake decides. The cutoff of step N is when its scale-up began:
// the gate's own record of when it let step N-1 continue (stepContinuedAnnotation),
// or, for step 1, when it first saw the step (stepSeenAt). The gating checks of step N
// are those of gatingChecks: the generated checks of the RolloutStepChecks of the Kruise
// Rollout, and the pod checks the kuberik Rollout selects that name batch N (the label
// rollouts.kruise.io/rollout-batch-id). A Deployment-level check, which is Pending while
// Kruise holds the Deployment, never blocks a step. A check that observes nothing
// (bake.Result.NotApplicable) is not Baked: it never lets the current step continue. A paused step continues
// when
//
//	(a) every RolloutTest of this step has passed (Succeeded or Skipped) at the
//	    current attempt, and
//	(b) every gating check is Baked per bake.Evaluate: Healthy, evaluated after
//	    the cutoff, and Healthy for its bake length counted from max(healthySince,
//	    cutoff): a Pending reading stops nothing, a real change in what the check
//	    observes (a new pod, a restart) restarts it; the length scaled by
//	    bakePercent for a patch.
//
// A step continues only when something was configured for it and is satisfied: at least
// one RolloutTest or gating check, and then all of them ((a) and (b) both). A step with
// neither (a traffic-only step) is never continued here: a human continues it, or
// Kruise's own pause duration does. A Failed gating check, or a failed RolloutTest, stalls
// the Rollout (BakeCheckFailed, RolloutTestFailed); a failed check is judged
// continuously (every stepCheckPoll while a canary runs), for the current step and
// the earlier ones, each against its own scale-up start. An AutoRollback attempt
// continues as soon as Kruise pauses, configured or not (a rollback is never gated). A kuberik Rollout whose current attempt has
// Failed stalls the step (RolloutFailed) whatever autoRollback says, and an invalid
// healthCheckSelector stalls it (InvalidHealthCheckSelector). Stalled and KuberikBakeHealthy are only
// written here, never used as inputs.
//
//nolint:gocyclo // the decision table of one step: failure, hold, tests, checks, approval, in that order
func (r *RolloutStepGateReconciler) reconcileFromChecks(ctx context.Context, rollout *kruiserolloutv1beta1.Rollout, kr *kuberikrolloutv1alpha1.Rollout) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	step := rollout.Status.CanaryStatus.CurrentStepIndex
	revision := rollout.Status.CanaryStatus.CanaryRevision
	attempt, _ := currentTry(kr)
	autoRollback := kr.Status.History[0].DeployKind == kuberikrolloutv1alpha1.DeployKindAutoRollback

	tests, err := r.listRolloutTests(ctx, rollout.Namespace, rollout.Name)
	if err != nil {
		return ctrl.Result{}, err
	}
	testsPassed, failedTest := true, ""
	hasTests := false
	var failedTestAt time.Time
	for i := range tests {
		t := &tests[i]
		if t.Spec.StepIndex != step {
			continue
		}
		hasTests = true
		switch {
		case observedTry(t) != attempt:
			testsPassed = false // not yet reset for this attempt
		case t.Status.Phase == rolloutv1alpha1.RolloutTestPhaseFailed || t.Status.Phase == rolloutv1alpha1.RolloutTestPhaseCancelled:
			testsPassed = false
			if failedTest == "" {
				failedTest = t.Name
				for _, c := range t.Status.Conditions {
					if c.Type == "Failed" && c.Status == metav1.ConditionTrue {
						failedTestAt = c.LastTransitionTime.Time
					}
				}
			}
		case t.Status.Phase != rolloutv1alpha1.RolloutTestPhaseSucceeded && t.Status.Phase != rolloutv1alpha1.RolloutTestPhaseSkipped:
			testsPassed = false
		}
	}

	// The retry-mode annotation applies to the first attempt bump after the
	// attempt that was current when it was first seen (recorded in
	// retryModeSeenAnnotation). It is cleared only when the retry annotation is
	// gone, the attempt is past the recorded one, and every RolloutTest of this
	// Kruise Rollout is Skipped at an attempt past it too. Correct by construction
	// for either order of mode and retry, and for tests already Skipped by an
	// earlier retry: those are at an attempt not greater than the record.
	if _, has := kr.Annotations[rolloutv1alpha1.RetryModeAnnotation]; has {
		seen, recorded := retryModeSeenTry(kr)
		if !recorded {
			if err := recordRetryModeSeen(ctx, r.Client, kr, attempt, true); err != nil {
				return ctrl.Result{RequeueAfter: 5 * time.Second}, err
			}
		} else if _, retryPending := kr.Annotations[kuberikrolloutv1alpha1.RetryAnnotation]; !retryPending && seen.Less(attempt) {
			done := true
			for i := range tests {
				if !seen.Less(observedTry(&tests[i])) || tests[i].Status.Phase != rolloutv1alpha1.RolloutTestPhaseSkipped {
					done = false
				}
			}
			if done {
				if err := clearRetryMode(ctx, r.Client, kr); err != nil {
					return ctrl.Result{RequeueAfter: 5 * time.Second}, err
				}
			}
		}
	} else if _, stale := kr.Annotations[retryModeSeenAnnotation]; stale {
		if err := clearRetryMode(ctx, r.Client, kr); err != nil {
			return ctrl.Result{RequeueAfter: 5 * time.Second}, err
		}
	}

	// The gating checks. A failure is judged continuously for the current canary
	// revision and attempt, on the current step and the earlier ones (a crash during
	// a step's scale-up does not wait for the step to pause); whether a step may
	// continue is decided only while it is paused and the tests are not what holds it.
	// The cutoff of a step is when its scale-up began: the gate's own record of when
	// it let the previous step continue, or, for step 1 (or when that record is
	// missing), when it first saw the step. Errors during the ramp are then part of
	// the step, not before it.
	v, err := r.stepVerdict(ctx, rollout, kr, revision, attempt, autoRollback, step)
	if err != nil {
		return ctrl.Result{RequeueAfter: 5 * time.Second}, err
	}
	paused, krFailed, invalidSelector := v.paused, v.krFailed, v.invalidSelector
	failedCheck, failedCheckName, allBaked, wait := v.failedCheck, v.failedCheckName, v.allBaked, v.wait

	failed, stalledReason, message := false, "", ""
	switch {
	case failedCheck != nil:
		failed, stalledReason = true, stalledReasonBakeFailed
		message = fmt.Sprintf("Health check %s failed for canary %s %s (%s). Rollout is paused and requires manual intervention.",
			failedCheckName, revision, attemptMarker(attempt), failedCheck.Reason)
	case krFailed:
		// The kuberik Rollout has failed this attempt (its cutoff is the deploy, so it
		// saw errors the step's own cutoff may not): never continue, whatever
		// autoRollback says.
		failed, stalledReason = true, stalledReasonRolloutFailed
		message = fmt.Sprintf("Rollout %s failed its bake for canary %s %s. Rollout is paused and requires manual intervention.",
			kr.Name, revision, attemptMarker(attempt))
	case invalidSelector != "" && strings.HasPrefix(invalidSelector, "RolloutStepCheck "):
		failed, stalledReason = true, stalledReasonStepCheckUnavailable
		message = fmt.Sprintf("%s, so step %d cannot be gated. Rollout is paused until it is.", invalidSelector, step)
	case invalidSelector != "":
		failed, stalledReason = true, stalledReasonInvalidSelector
		message = fmt.Sprintf("Rollout %s has an invalid healthCheckSelector (%s), so the step cannot be gated. Rollout is paused and requires manual intervention.",
			kr.Name, invalidSelector)
	case failedTest != "":
		failed, stalledReason = true, reasonRolloutTestFailed
		message = fmt.Sprintf("Rollout tests failed for current step (test %s, step %d) %s", failedTest, step, attemptMarker(attempt))
	}

	// A stall is a claim about the attempt the gate read. A retry or a new deploy written
	// since (the read may be a cache behind, and the pass above took time) makes that claim
	// someone else's: drop it, the next pass reads the new attempt.
	if failed {
		var live kuberikrolloutv1alpha1.Rollout
		if err := r.reader().Get(ctx, client.ObjectKeyFromObject(kr), &live); err != nil {
			log.Error(err, "failed to re-read the kuberik Rollout before stalling")
			return ctrl.Result{RequeueAfter: 5 * time.Second}, err
		}
		if attemptMoved(kr, &live) {
			log.Info("The kuberik Rollout moved to another attempt while the gate was deciding, not stalling for the old one")
			return ctrl.Result{RequeueAfter: time.Second}, nil
		}
	}

	// The time a stall is stamped with comes from the evidence, never from the clock, and
	// never from later than the clock: a transition time ahead of now can be read as an
	// error of an attempt that begins before it (a retry in the same second, another
	// Rollout deploying through the shared check). When the causal stamp
	// max(evidence, cutoff + 1s) is still in the future, nothing is written yet: the gate
	// looks again at that instant.
	var stallAt *metav1.Time
	if failed {
		// A RolloutFailed stall is the echo of the kuberik Rollout's own failure: it is
		// stamped with that failure's time (the entry's bakeEndTime), never with a read that
		// may be late, so it can never look like an error of a newer release.
		switch {
		case stalledReason == stalledReasonRolloutFailed && len(kr.Status.History) > 0:
			stallAt = kr.Status.History[0].BakeEndTime
		case stalledReason == stalledReasonBakeFailed && failedCheck != nil:
			// The evidence's time: the check's error (or its timeout deadline). The check was
			// judged against this attempt's step start, so the evidence belongs to the
			// attempt; it cannot predate its cutoff.
			stallAt = causalStall(failedCheck.FailedAt, attemptCutoff(kr))
		case stalledReason == reasonRolloutTestFailed:
			// A test of the current attempt (ObservedAttempt equals it) finished after the
			// attempt began.
			stallAt = causalStall(failedTestAt, attemptCutoff(kr))
		}
		if stallAt != nil {
			if wait := time.Until(stallAt.Time); wait > 0 {
				// The causal stamp is not reached yet (the evidence is in the attempt's first
				// second, or a node's clock runs ahead): nothing is written until it is, so the
				// step stays as it is meanwhile.
				log.Info("Stall not stamped yet: the causal time is still ahead of the clock", "reason", stalledReason, "stamp", stallAt.Format(time.RFC3339), "wait", wait.String())
				if r.Recorder != nil {
					r.Recorder.Eventf(rollout, corev1.EventTypeNormal, "StallPending", "%s: waiting %s for the stamp %s", stalledReason, wait.Round(time.Millisecond), stallAt.Format(time.RFC3339))
				}
				return ctrl.Result{RequeueAfter: wait + 20*time.Millisecond}, nil
			}
		}
	}

	// Conditions are outputs only. Any Stalled other than the current attempt's
	// failure (an earlier attempt's, or one from before the upgrade) is cleared.
	modified := r.syncBakeHealthCondition(rollout, failedCheck != nil, message)
	if failed {
		stalled, err := r.setStalledCondition(ctx, rollout, step, stalledReason, message, stallAt)
		if err != nil {
			return ctrl.Result{}, err
		}
		modified = modified || stalled
	} else if clearStalledWithReason(rollout, "") {
		modified = true
	}
	if modified {
		if err := r.Status().Update(ctx, rollout); err != nil {
			log.Error(err, "failed to update Stalled/BakeHealthy conditions from the gating checks")
			return ctrl.Result{RequeueAfter: 5 * time.Second}, err
		}
	}
	if failed {
		log.Info("Blocking canary progression", "reason", stalledReason)
		return ctrl.Result{}, nil
	}
	if !paused {
		// Nothing watches the checks: look again while the canary runs, so a failure
		// during a step's scale-up is found within seconds.
		if autoRollback {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{RequeueAfter: stepCheckPoll}, nil
	}
	if !autoRollback {
		if !hasTests && !v.hasStepChecks {
			// The user configured nothing to continue this step (no RolloutTest, no step
			// check), so nobody here does: it waits for a human, or for Kruise's own pause
			// duration. Nothing is written. The poll only notices a check the kuberik
			// Rollout selects later, which no watch of this controller sees.
			log.V(1).Info("Step has no RolloutTest and no step check, leaving it paused", "step", step)
			return ctrl.Result{RequeueAfter: unconfiguredStepPoll}, nil
		}
		if !testsPassed {
			return ctrl.Result{}, nil
		}
		if !allBaked {
			// Wake up when the first gating check could be Baked; the checks' own
			// evaluations arrive without any event this gate watches.
			if wait <= 0 || wait > 5*time.Second {
				wait = 5 * time.Second
			}
			return ctrl.Result{RequeueAfter: wait}, nil
		}
	}
	log.Info("Step may continue, unpausing", "step", step, "autoRollback", autoRollback)
	// Record when this step was let go: the next step's scale-up begins then.
	if _, err := r.recordStepNote(ctx, rollout, stepContinuedAnnotation, revision, attempt, step); err != nil {
		return ctrl.Result{RequeueAfter: 5 * time.Second}, err
	}
	if err := r.unpauseStep(ctx, rollout, step); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

// stepVerdict is what the gating checks of a step say about it.
type stepVerdict struct {
	paused bool
	// krFailed: the kuberik Rollout has failed its current attempt.
	krFailed bool
	// invalidSelector is why the checks of the current step cannot be listed.
	invalidSelector string
	// failedCheck is the first failed gating check of the current or an earlier step.
	failedCheck     *bake.Result
	failedCheckName string
	// hasStepChecks: at least one check gates the current step.
	hasStepChecks bool
	// allBaked: every check gating the current step is Baked; wait is the shortest time
	// until one of them could be.
	allBaked bool
	wait     time.Duration
}

// stepVerdict judges the gating checks of the current step and, for failures, of the earlier
// ones, each against its own scale-up start. It records the step's start on the Kruise Rollout.
func (r *RolloutStepGateReconciler) stepVerdict(ctx context.Context, rollout *kruiserolloutv1beta1.Rollout, kr *kuberikrolloutv1alpha1.Rollout, revision string, attempt Try, autoRollback bool, step int32) (stepVerdict, error) {
	v := stepVerdict{allBaked: true}
	v.paused = r.isStepPaused(rollout)
	firstSeen, err := r.stepSeenAt(ctx, rollout, revision, attempt, step)
	if err != nil {
		return v, err
	}
	seenAt := firstSeen
	if step > 1 {
		if t, ok := stepNote(rollout, stepContinuedAnnotation, revision, attempt, step-1); ok && t.Before(seenAt) {
			seenAt = t
		}
	}
	starts, err := r.recordStepStart(ctx, rollout, revision, attempt, step, seenAt)
	if err != nil {
		return v, err
	}
	v.krFailed = len(kr.Status.History) > 0 && k8sptr.Deref(kr.Status.History[0].BakeStatus, "") == kuberikrolloutv1alpha1.BakeStatusFailed
	if !autoRollback {
		percent, err := r.latchedPercent(ctx, rollout, kr, revision)
		if err != nil {
			return v, err
		}
		now := time.Now()
		// The gate also counts a reading fresh when the check's observedRollouts entry for the kuberik
		// Rollout equals the (deployment, attempt) of the try the gate read (and the status is not the
		// reset): on a retry the generic reconciler resets the check and the provider's answer may land
		// before this step's start, with nothing writing the check again, so time alone never turns fresh.
		reader := &bake.Reader{Namespace: kr.Namespace, Name: kr.Name, DeploymentID: attempt.Deployment, Attempt: attempt.Attempt}
		for j := int32(1); j <= step; j++ {
			cutoff := seenAt
			if j < step {
				// An earlier step's own scale-up start; before the record existed
				// (an upgrade mid-canary) the earliest start known.
				if t, ok := starts[j]; ok {
					cutoff = t
				} else {
					for _, t := range starts {
						if t.Before(cutoff) {
							cutoff = t
						}
					}
				}
			}
			checks, invalid, err := r.gatingChecks(ctx, rollout, kr, j)
			if err != nil {
				return v, err
			}
			if j == step {
				v.invalidSelector = invalid
				v.hasStepChecks = len(checks) > 0
			}
			for i := range checks {
				hc := &checks[i]
				res := bake.EvaluateFor(hc.Status, hc.Spec.Bake, cutoff, reader, percent, now)
				switch {
				case res.Failed:
					if v.failedCheck == nil {
						res := res
						v.failedCheck, v.failedCheckName = &res, hc.Namespace+"/"+hc.Name
					}
				case j == step && !res.Baked:
					// Includes res.NotApplicable (an empty selection): the Rollout skips such a
					// check, but for the current step it means the step's pods are not seen yet.
					v.allBaked = false
					if res.Remaining > 0 && (v.wait == 0 || res.Remaining < v.wait) {
						v.wait = res.Remaining
					}
				}
			}
		}
	}

	return v, nil
}

// gatingChecks are the checks that gate a step N. Two sources, nothing else:
//
//   - the HealthChecks generated for the RolloutStepChecks of this Kruise Rollout (the
//     batch of a generated check is its stepIndex), and
//   - the checks the kuberik Rollout selects (spec.healthCheckSelector) that are pod checks
//     (a ResourceHealthCheck of kind Pod) whose target selector names batch N by Kruise's
//     batch label: a hand-written ResourceHealthCheck still works when the Rollout selects it.
//
// A check that names another batch, or none, does not gate step N. The union gates. A
// RolloutStepCheck that cannot be generated is returned as a reason (invalid) and the
// step stalls with it, as does an invalid healthCheckSelector. A check that observes
// nothing yet (the pods of the step are not labelled) is not satisfied: the gate waits
// for it to see them, whatever a Rollout would do with it (bake.Result.NotApplicable).
func (r *RolloutStepGateReconciler) gatingChecks(ctx context.Context, rollout *kruiserolloutv1beta1.Rollout, kr *kuberikrolloutv1alpha1.Rollout, step int32) (checks []kuberikrolloutv1alpha1.HealthCheck, invalid string, err error) {
	generated, unavailable, gerr := r.generatedStepChecks(ctx, rollout)
	if gerr != nil {
		return nil, "", gerr
	}
	if unavailable != "" {
		return nil, unavailable, nil
	}
	selected, invalid, err := r.selectedChecks(ctx, kr)
	if err != nil || invalid != "" {
		return nil, invalid, err
	}
	var candidates []kuberikrolloutv1alpha1.HealthCheck
	for _, hc := range selected {
		isPod, _, ok, err := r.podCheckOf(ctx, &hc)
		if err != nil {
			return nil, "", err
		}
		if ok && isPod {
			candidates = append(candidates, hc)
		}
	}
	candidates = mergeChecks(candidates, generated)
	var own []kuberikrolloutv1alpha1.HealthCheck
	for _, hc := range candidates {
		_, batch, _, err := r.podCheckOf(ctx, &hc)
		if err != nil {
			return nil, "", err
		}
		if batch == strconv.Itoa(int(step)) {
			own = append(own, hc)
		}
	}
	return own, "", nil
}

// stalledReasonStepCheckUnavailable is the Stalled reason while a RolloutStepCheck of the
// Kruise Rollout has no usable HealthCheck: a step check that cannot be generated never
// lets a step pass.
const stalledReasonStepCheckUnavailable = "StepCheckUnavailable"

// rolloutStepChecks are the RolloutStepChecks of a Kruise Rollout.
func (r *RolloutStepGateReconciler) rolloutStepChecks(ctx context.Context, rollout *kruiserolloutv1beta1.Rollout) ([]rolloutv1alpha1.RolloutStepCheck, error) {
	var all rolloutv1alpha1.RolloutStepCheckList
	if err := r.List(ctx, &all, client.InNamespace(rollout.Namespace)); err != nil {
		return nil, err
	}
	var out []rolloutv1alpha1.RolloutStepCheck
	for _, c := range all.Items {
		if c.Spec.RolloutName == rollout.Name {
			out = append(out, c)
		}
	}
	return out, nil
}

// generatedStepChecks are the HealthChecks generated for the RolloutStepChecks of the Kruise
// Rollout (nil when it has none). unavailable is a reason, prefixed "RolloutStepCheck ", when
// any of them cannot gate: its Ready is not True, or the HealthCheck it names is not there
// yet. The gate stalls with it rather than let a step pass unchecked.
func (r *RolloutStepGateReconciler) generatedStepChecks(ctx context.Context, rollout *kruiserolloutv1beta1.Rollout) (checks []kuberikrolloutv1alpha1.HealthCheck, unavailable string, err error) {
	rscs, err := r.rolloutStepChecks(ctx, rollout)
	if err != nil || len(rscs) == 0 {
		return nil, "", err
	}
	checks = []kuberikrolloutv1alpha1.HealthCheck{}
	for i := range rscs {
		c := &rscs[i]
		ready := meta.FindStatusCondition(c.Status.Conditions, rolloutv1alpha1.StepCheckReady)
		switch {
		case ready == nil:
			return nil, fmt.Sprintf("RolloutStepCheck %s has no status yet", c.Name), nil
		case ready.Status != metav1.ConditionTrue:
			return nil, fmt.Sprintf("RolloutStepCheck %s is not Ready (%s): %s", c.Name, ready.Reason, ready.Message), nil
		}
		var hc kuberikrolloutv1alpha1.HealthCheck
		if err := r.Get(ctx, client.ObjectKey{Namespace: c.Namespace, Name: c.Status.HealthCheckName}, &hc); err != nil {
			if apierrors.IsNotFound(err) {
				return nil, fmt.Sprintf("RolloutStepCheck %s: HealthCheck %q is not generated yet", c.Name, c.Status.HealthCheckName), nil
			}
			return nil, "", err
		}
		checks = append(checks, hc)
	}
	return checks, "", nil
}

// mergeChecks is the union of two lists of checks by namespace/name.
func mergeChecks(a, b []kuberikrolloutv1alpha1.HealthCheck) []kuberikrolloutv1alpha1.HealthCheck {
	seen := map[string]bool{}
	for _, c := range a {
		seen[c.Namespace+"/"+c.Name] = true
	}
	for _, c := range b {
		if !seen[c.Namespace+"/"+c.Name] {
			a = append(a, c)
		}
	}
	return a
}

// selectedChecks lists the checks the kuberik Rollout's healthCheckSelector selects.
func (r *RolloutStepGateReconciler) selectedChecks(ctx context.Context, kr *kuberikrolloutv1alpha1.Rollout) (checks []kuberikrolloutv1alpha1.HealthCheck, invalid string, err error) {
	sel := kr.Spec.HealthCheckSelector
	if sel == nil || sel.GetSelector() == nil {
		return nil, "", nil
	}
	selector, err := metav1.LabelSelectorAsSelector(sel.GetSelector())
	if err != nil {
		return nil, "selector: " + err.Error(), nil
	}
	namespaces := []string{kr.Namespace}
	if nsSel := sel.GetNamespaceSelector(); nsSel != nil {
		nss, err := metav1.LabelSelectorAsSelector(nsSel)
		if err != nil {
			return nil, "namespaceSelector: " + err.Error(), nil
		}
		var list corev1.NamespaceList
		if err := r.List(ctx, &list); err != nil {
			return nil, "", err
		}
		namespaces = nil
		for _, n := range list.Items {
			if nss.Matches(labels.Set(n.Labels)) {
				namespaces = append(namespaces, n.Name)
			}
		}
	}
	for _, ns := range namespaces {
		var list kuberikrolloutv1alpha1.HealthCheckList
		if err := r.List(ctx, &list, client.InNamespace(ns), client.MatchingLabelsSelector{Selector: selector}); err != nil {
			return nil, "", err
		}
		checks = append(checks, list.Items...)
	}
	return checks, "", nil
}

// podCheckOf says whether a check is a pod check and which Kruise batch it names
// ("" none). The generated HealthCheck's own labels answer it (target-kind and
// batch-id, stamped by the ResourceHealthCheck generator); a check without the
// label falls back to the ResourceHealthCheck its sourceRef names. ok is false for a
// check that is not made by a ResourceHealthCheck.
func (r *RolloutStepGateReconciler) podCheckOf(ctx context.Context, hc *kuberikrolloutv1alpha1.HealthCheck) (isPod bool, batch string, ok bool, err error) {
	if kind, has := hc.Labels[kuberikrolloutv1alpha1.ResourceTargetKindLabel]; has {
		// A check applied by a Kustomization or HelmRelease is not a kstatus pod check.
		kstatus := hc.Spec.Class == nil || *hc.Spec.Class == "kstatus"
		return kind == podKind && kstatus, hc.Labels[kuberikrolloutv1alpha1.ResourceTargetBatchLabel], true, nil
	}
	ref := hc.Spec.SourceRef
	if ref == nil || ref.Kind != "ResourceHealthCheck" {
		return false, "", false, nil
	}
	var rhc kuberikrolloutv1alpha1.ResourceHealthCheck
	if err := r.Get(ctx, types.NamespacedName{Namespace: hc.Namespace, Name: ref.Name}, &rhc); err != nil {
		if apierrors.IsNotFound(err) {
			return false, "", false, nil
		}
		return false, "", false, err
	}
	t := rhc.Spec.Target
	if t.AppliedBy != nil || t.Group != "" || t.Kind != podKind {
		return false, "", true, nil
	}
	if t.Selector != nil {
		batch = t.Selector.MatchLabels[batchIDLabel]
	}
	return true, batch, true, nil
}

// latchedPercent is spec.patches.bakePercent for a patch, read once per canary
// revision and kept in an annotation of the Kruise Rollout. nil means no scaling.
func (r *RolloutStepGateReconciler) latchedPercent(ctx context.Context, rollout *kruiserolloutv1beta1.Rollout, kr *kuberikrolloutv1alpha1.Rollout, revision string) (*int32, error) {
	prefix := revision + "@"
	if v, ok := rollout.Annotations[bakePercentAnnotation]; ok && strings.HasPrefix(v, prefix) {
		n, err := strconv.Atoi(strings.TrimPrefix(v, prefix))
		if err == nil && n > 0 {
			p := int32(n)
			return &p, nil
		}
		return nil, nil
	}
	pct := int32(0)
	if len(kr.Status.History) > 0 && kr.Status.History[0].Version.Patches != "" && kr.Spec.Patches != nil && kr.Spec.Patches.BakePercent != nil {
		pct = *kr.Spec.Patches.BakePercent
	}
	patch := client.MergeFrom(rollout.DeepCopy())
	if rollout.Annotations == nil {
		rollout.Annotations = map[string]string{}
	}
	rollout.Annotations[bakePercentAnnotation] = fmt.Sprintf("%s@%d", revision, pct)
	if err := r.Patch(ctx, rollout, patch); err != nil {
		return nil, err
	}
	if pct == 0 {
		return nil, nil
	}
	return &pct, nil
}

// stepStartAnnotation records stepSeenAt: when the gate first saw the step
// paused for a canary revision at an attempt, as "<revision>/<attempt>/<step>@<RFC3339>".
const stepStartAnnotation = "internal.rollout.kuberik.io/step-start"

// stepStartsAnnotation records the scale-up start of every step of a canary revision
// and attempt seen so far: "<revision>/<attempt>:<step>@<RFC3339>,<step>@<RFC3339>".
// The step-start and step-continued notes hold only the newest step, so an earlier
// step's check could not be judged against its own cutoff without it.
const stepStartsAnnotation = "internal.rollout.kuberik.io/step-starts"

// stepCheckPoll is how often the gate looks at the checks of a running canary
// while no step is paused.
const stepCheckPoll = 10 * time.Second

// stepStarts reads stepStartsAnnotation for exactly this revision and attempt.
func stepStarts(rollout *kruiserolloutv1beta1.Rollout, revision string, attempt Try) map[int32]time.Time {
	out := map[int32]time.Time{}
	prefix := fmt.Sprintf("%s/%s:", revision, attempt)
	v, ok := rollout.Annotations[stepStartsAnnotation]
	if !ok || !strings.HasPrefix(v, prefix) {
		return out
	}
	for _, kv := range strings.Split(strings.TrimPrefix(v, prefix), ",") {
		idx, ts, ok := strings.Cut(kv, "@")
		if !ok {
			continue
		}
		n, err := strconv.Atoi(idx)
		if err != nil {
			continue
		}
		if t, err := time.Parse(time.RFC3339Nano, ts); err == nil {
			out[int32(n)] = t
		}
	}
	return out
}

// recordStepStart records the scale-up start of step once (never moved afterwards)
// and returns every step start known for this revision and attempt.
func (r *RolloutStepGateReconciler) recordStepStart(ctx context.Context, rollout *kruiserolloutv1beta1.Rollout, revision string, attempt Try, step int32, at time.Time) (map[int32]time.Time, error) {
	starts := stepStarts(rollout, revision, attempt)
	if _, ok := starts[step]; ok {
		return starts, nil
	}
	starts[step] = at
	var steps []int
	for n := range starts {
		steps = append(steps, int(n))
	}
	sort.Ints(steps)
	var parts []string
	for _, n := range steps {
		parts = append(parts, fmt.Sprintf("%d@%s", n, starts[int32(n)].Format(time.RFC3339Nano)))
	}
	patch := client.MergeFrom(rollout.DeepCopy())
	if rollout.Annotations == nil {
		rollout.Annotations = map[string]string{}
	}
	rollout.Annotations[stepStartsAnnotation] = fmt.Sprintf("%s/%s:%s", revision, attempt, strings.Join(parts, ","))
	if err := r.Patch(ctx, rollout, patch); err != nil {
		return nil, err
	}
	return starts, nil
}

// stepContinuedAnnotation records when the gate let a step continue, in the same
// form: the scale-up of the next step begins then, so it is that step's cutoff.
const stepContinuedAnnotation = "internal.rollout.kuberik.io/step-continued"

// stepNote reads the time recorded in an annotation for exactly this revision, attempt and step.
func stepNote(rollout *kruiserolloutv1beta1.Rollout, annotation, revision string, attempt Try, step int32) (time.Time, bool) {
	prefix := fmt.Sprintf("%s/%s/%d@", revision, attempt, step)
	if v, ok := rollout.Annotations[annotation]; ok && strings.HasPrefix(v, prefix) {
		if t, err := time.Parse(time.RFC3339Nano, strings.TrimPrefix(v, prefix)); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// recordStepNote returns the recorded time, recording now when there is none for this step.
func (r *RolloutStepGateReconciler) recordStepNote(ctx context.Context, rollout *kruiserolloutv1beta1.Rollout, annotation, revision string, attempt Try, step int32) (time.Time, error) {
	if t, ok := stepNote(rollout, annotation, revision, attempt, step); ok {
		return t, nil
	}
	// Whole seconds, like every time a HealthCheck carries.
	now := time.Now().Truncate(time.Second)
	patch := client.MergeFrom(rollout.DeepCopy())
	if rollout.Annotations == nil {
		rollout.Annotations = map[string]string{}
	}
	rollout.Annotations[annotation] = fmt.Sprintf("%s/%s/%d@%s", revision, attempt, step, now.Format(time.RFC3339Nano))
	if err := r.Patch(ctx, rollout, patch); err != nil {
		return time.Time{}, err
	}
	return now, nil
}

func (r *RolloutStepGateReconciler) stepSeenAt(ctx context.Context, rollout *kruiserolloutv1beta1.Rollout, revision string, attempt Try, step int32) (time.Time, error) {
	return r.recordStepNote(ctx, rollout, stepStartAnnotation, revision, attempt, step)
}

// clearStalledWithReason sets Stalled to False when it is True with the given
// reason; an empty reason matches any. Nothing but the current try's failure
// justifies a Stalled, so any other one (including one left from before the
// upgrade) is cleared.
func clearStalledWithReason(rollout *kruiserolloutv1beta1.Rollout, reason string) bool {
	for _, c := range rollout.Status.Conditions {
		if c.Type == kruiserolloutv1beta1.RolloutConditionType("Stalled") && c.Status == corev1.ConditionTrue && (reason == "" || c.Reason == reason) {
			clearStalledConditionIn(rollout)
			return true
		}
	}
	return false
}

// listRolloutTests lists every RolloutTest aimed at one Kruise Rollout.
func (r *RolloutStepGateReconciler) listRolloutTests(ctx context.Context, namespace, rolloutName string) ([]rolloutv1alpha1.RolloutTest, error) {
	var tests rolloutv1alpha1.RolloutTestList
	if err := r.List(ctx, &tests, client.InNamespace(namespace)); err != nil {
		return nil, err
	}
	var out []rolloutv1alpha1.RolloutTest
	for _, t := range tests.Items {
		if t.Spec.RolloutName == rolloutName {
			out = append(out, t)
		}
	}
	return out, nil
}

// hasLegacyStepTimers reports whether the Kruise Rollout carries the legacy
// step-N-bake-time or step-N-ready-timeout annotation for the step. Those timers
// are the step gate's own (the bake engine no longer reads them), so such a step
// runs the legacy path, timers and all.
func (r *RolloutStepGateReconciler) hasLegacyStepTimers(rollout *kruiserolloutv1beta1.Rollout, step int32) bool {
	return r.getStepAnnotation(rollout, step, annotationStepBakeTimePrefix) != "" ||
		r.getStepAnnotation(rollout, step, annotationStepReadyTimeoutPrefix) != ""
}
