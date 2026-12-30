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
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	kustomizev1 "github.com/fluxcd/kustomize-controller/api/v1"
	rolloutv1alpha1 "github.com/kuberik/openkruise-controller/api/v1alpha1"
	kuberikrolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
	kruiserolloutv1beta1 "github.com/openkruise/kruise-rollout-api/rollouts/v1beta1"
)

// rolloutTestJobLabel labels the Jobs a RolloutTest owns with the test's name.
const rolloutTestJobLabel = "rollout-test"

// Condition reasons shared by the RolloutTest and RolloutStepGate reconcilers.
const (
	reasonTestSkipped  = "TestSkipped"
	reasonJobCancelled = "JobCancelled"
	reasonStepAdvanced = "StepAdvanced"
)

// kuberikRetryResolver resolves the Kustomization → kuberik Rollout linkage for
// the RolloutTest reconciler. Extracted as a variable so tests can inject a
// fake.
var kuberikRetryResolver = findKuberikRolloutForKustomization

// RolloutTestReconciler reconciles a RolloutTest object
type RolloutTestReconciler struct {
	client.Client
	Scheme *runtime.Scheme
}

// +kubebuilder:rbac:groups=rollout.kuberik.com,resources=rollouttests,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=rollout.kuberik.com,resources=rollouttests/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=rollout.kuberik.com,resources=rollouttests/finalizers,verbs=update
// +kubebuilder:rbac:groups=rollouts.kruise.io,resources=rollouts,verbs=get;list;watch
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;update;patch;delete

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
func (r *RolloutTestReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	var rolloutTest rolloutv1alpha1.RolloutTest
	if err := r.Get(ctx, req.NamespacedName, &rolloutTest); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// List Jobs owned by this RolloutTest
	var jobs batchv1.JobList
	if err := r.List(ctx, &jobs, client.InNamespace(req.Namespace), client.MatchingLabels{rolloutTestJobLabel: req.Name}); err != nil {
		log.Error(err, "unable to list child Jobs")
		return ctrl.Result{}, err
	}

	// Fetch the Rollout to check current state
	var rollout kruiserolloutv1beta1.Rollout
	if err := r.Get(ctx, types.NamespacedName{Name: rolloutTest.Spec.RolloutName, Namespace: rolloutTest.Namespace}, &rollout); err != nil {
		if errors.IsNotFound(err) {
			// Rollout not found, wait
			log.Info("Rollout not found", "rolloutName", rolloutTest.Spec.RolloutName)
			return ctrl.Result{}, nil // Retry when Rollout is created (via Watch)
		}
		log.Error(err, "unable to fetch Rollout")
		return ctrl.Result{}, err
	}

	// When a kuberik Rollout manages the Kruise Rollout, the test runs per try: the
	// pair (history[0].id, history[0].attempt), compared by equality and never by
	// time (attempt alone restarts at 1 with every deployment). try is nil outside
	// Kuberik, where the old behaviour applies unchanged.
	var attempt *Try
	skipRetry := false
	var kuberikRollout *kuberikrolloutv1alpha1.Rollout
	if kr, err := findKuberikRollout(ctx, r.Client, &rollout, func(ctx context.Context, k *kustomizev1.Kustomization) (*kuberikrolloutv1alpha1.Rollout, error) {
		return kuberikRetryResolver(ctx, r.Client, k)
	}); err != nil {
		log.Error(err, "unable to resolve the kuberik Rollout")
		return ctrl.Result{}, err
	} else if a, ok := currentTry(kr); ok {
		attempt = &a
		kuberikRollout = kr
		_, hasMode := kr.Annotations[rolloutv1alpha1.RetryModeAnnotation]
		skipRetry = hasMode && retryModeFromAnnotation(kr) == rolloutv1alpha1.RetryModeSkip
	}

	if attempt != nil {
		if attempt.Less(observedTry(&rolloutTest)) {
			// The kuberik Rollout we read is older than the test: a stale cache.
			// Never reset backwards; wait for the read to catch up.
			log.Info("Test is ahead of the kuberik Rollout read, waiting", "observedTry", observedTry(&rolloutTest).String(), "try", attempt.String())
			return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
		}
		if observedTry(&rolloutTest) != *attempt {
			return r.resetForAttempt(ctx, &rolloutTest, jobs.Items, *attempt, skipRetry, kuberikRollout)
		}
		if labelTry(rolloutTest.Labels) != *attempt || rolloutTest.Labels[AttemptLabel] == "" || rolloutTest.Labels[DeploymentLabel] == "" {
			// Status already carries the attempt; the label that publishes it follows.
			if err := r.setAttemptLabel(ctx, &rolloutTest, *attempt); err != nil {
				return ctrl.Result{}, err
			}
		}
	}

	// The Job of this run: the one labelled with the test's observedAttempt.
	// Jobs of any other attempt are leftovers; their results are never read.
	var job *batchv1.Job
	for i := range jobs.Items {
		if attempt != nil && labelTry(jobs.Items[i].Labels) != observedTry(&rolloutTest) {
			if jobs.Items[i].DeletionTimestamp == nil {
				if err := r.Delete(ctx, &jobs.Items[i], client.PropagationPolicy(metav1.DeletePropagationBackground)); err != nil && !errors.IsNotFound(err) {
					return ctrl.Result{}, err
				}
			}
			continue
		}
		job = &jobs.Items[i]
		break
	}
	if job != nil {
		// Refetch the job to get the latest status
		var latestJob batchv1.Job
		if err := r.Get(ctx, types.NamespacedName{Name: job.Name, Namespace: job.Namespace}, &latestJob); err == nil && (attempt == nil || labelTry(latestJob.Labels) == observedTry(&rolloutTest)) {
			job = &latestJob
		}
	}

	// If Job exists, check if the canary revision has changed or step has moved forward
	if job != nil {
		// Check the job's revision label
		jobRevision := job.Labels["rollout.kuberik.io/canary-revision"]

		// Check if rollout has moved to a different step (manually approved) or is stalled
		// If CurrentStepIndex is no longer at the RolloutTest's StepIndex, or Rollout is Stalled, cancel the job
		isStalled, stallReason := r.isRolloutStalled(&rollout)
		bakeFailed := r.isBakeFailed(&rollout, attempt)
		// If stalled because a RolloutTest failed, do NOT cancel the job — the test
		// failure is the meaningful result and must be preserved as Failed. This holds
		// even when the bake has also failed: a broken deployment commonly fails both
		// the test and the bake (KuberikBakeHealthy=False), and cancelling here would
		// mask the real test failure by reporting Cancelled instead of Failed.
		testFailedStall := isStalled && stallReason == reasonRolloutTestFailed
		shouldCancel := !testFailedStall && (isStalled || bakeFailed)
		// Same stale-Stalled guard as the no-job branch: if a retry postdates the
		// Stalled transition, the stepgate is unwinding the stall — don't delete
		// the Job based on a condition that's about to be cleared.
		if shouldCancel && isStalled && !bakeFailed && attempt != nil && stalledStaleForTry(&rollout, *attempt) {
			log.Info("Rollout stalled but the stall is from another attempt — leaving job intact", "reason", stallReason)
			shouldCancel = false
		} else if shouldCancel && isStalled && !bakeFailed && attempt == nil {
			retryCutoff := r.lookupKuberikRetryCutoff(ctx, &rollout)
			if stalledBefore(&rollout, retryCutoff) {
				log.Info("Rollout stalled but stall predates retry — leaving job intact",
					"reason", stallReason,
					"retryCutoff", retryCutoff.Format(time.RFC3339))
				shouldCancel = false
			}
		}

		if rollout.Status.CurrentStepIndex != rolloutTest.Spec.StepIndex || shouldCancel {
			cancellationMessage := "Test job was cancelled because rollout step moved forward"
			if shouldCancel {
				if bakeFailed {
					log.Info("Kuberik rollout bake failed, cancelling job")
					cancellationMessage = "Test job was cancelled because kuberik rollout bake failed"
				} else {
					log.Info("Rollout is stalled (non-test reason), cancelling job", "reason", stallReason)
					cancellationMessage = fmt.Sprintf("Test job was cancelled because rollout is stalled (%s)", stallReason)
				}
			} else {
				log.Info("Rollout step changed, cancelling job",
					"currentStep", rollout.Status.CurrentStepIndex,
					"testStep", rolloutTest.Spec.StepIndex)
			}
			// If job finished checking, update status before deletion to preserve Succeeded/Failed state
			if r.isJobSucceeded(job) || r.isJobFailed(job) {
				// Update status to preserve terminal state (Succeeded/Failed)
				// The cache is automatically updated by controller-runtime
				_, _ = r.updateStatus(ctx, &rolloutTest, job)
			}

			if err := r.Delete(ctx, job, client.PropagationPolicy(metav1.DeletePropagationBackground)); err != nil && !errors.IsNotFound(err) {
				log.Error(err, "failed to delete job")
				return ctrl.Result{}, err
			}
			// Only update status if test was still running or pending
			// If test already succeeded or failed, preserve that status until new canary revision
			if rolloutTest.Status.Phase == rolloutv1alpha1.RolloutTestPhaseRunning ||
				rolloutTest.Status.Phase == rolloutv1alpha1.RolloutTestPhasePending {
				// Reset status fields and set phase to Cancelled
				rolloutTest.Status.JobName = ""
				rolloutTest.Status.Phase = rolloutv1alpha1.RolloutTestPhaseCancelled
				rolloutTest.Status.RetryCount = 0
				rolloutTest.Status.ActivePods = 0
				rolloutTest.Status.SucceededPods = 0
				rolloutTest.Status.FailedPods = 0

				// Update conditions to reflect cancellation
				// Ready is True because cancellation is a final state - nothing more to do
				meta.SetStatusCondition(&rolloutTest.Status.Conditions, metav1.Condition{
					Type:               rolloutv1alpha1.RolloutTestConditionReady,
					Status:             metav1.ConditionTrue,
					ObservedGeneration: rolloutTest.Generation,
					Reason:             reasonJobCancelled,
					Message:            cancellationMessage,
					LastTransitionTime: metav1.Now(),
				})
				meta.SetStatusCondition(&rolloutTest.Status.Conditions, metav1.Condition{
					Type:               rolloutv1alpha1.RolloutTestConditionFailed,
					Status:             metav1.ConditionFalse,
					ObservedGeneration: rolloutTest.Generation,
					Reason:             reasonJobCancelled,
					Message:            cancellationMessage,
					LastTransitionTime: metav1.Now(),
				})
				meta.SetStatusCondition(&rolloutTest.Status.Conditions, metav1.Condition{
					Type:               rolloutv1alpha1.RolloutTestConditionStalled,
					Status:             metav1.ConditionFalse,
					ObservedGeneration: rolloutTest.Generation,
					Reason:             reasonJobCancelled,
					Message:            cancellationMessage,
					LastTransitionTime: metav1.Now(),
				})

				if err := r.Status().Update(ctx, &rolloutTest); err != nil {
					log.Error(err, "failed to update status after job cancellation")
					return ctrl.Result{}, err
				}
			} else {
				// Test is in terminal state (Succeeded/Failed), preserve phase but clear Stalled condition
				// The step has moved forward, so the test is no longer blocking progress
				stalledCondition := meta.FindStatusCondition(rolloutTest.Status.Conditions, rolloutv1alpha1.RolloutTestConditionStalled)
				if stalledCondition != nil && stalledCondition.Status == metav1.ConditionTrue {
					meta.SetStatusCondition(&rolloutTest.Status.Conditions, metav1.Condition{
						Type:               rolloutv1alpha1.RolloutTestConditionReady,
						Status:             metav1.ConditionTrue,
						ObservedGeneration: rolloutTest.Generation,
						Reason:             reasonStepAdvanced,
						Message:            "Step moved forward, test result is final",
						LastTransitionTime: metav1.Now(),
					})
					meta.SetStatusCondition(&rolloutTest.Status.Conditions, metav1.Condition{
						Type:               rolloutv1alpha1.RolloutTestConditionStalled,
						Status:             metav1.ConditionFalse,
						ObservedGeneration: rolloutTest.Generation,
						Reason:             reasonStepAdvanced,
						Message:            "Step moved forward, test is no longer blocking progress",
						LastTransitionTime: metav1.Now(),
					})
					if err := r.Status().Update(ctx, &rolloutTest); err != nil {
						log.Error(err, "failed to clear Stalled condition after step advance")
						return ctrl.Result{}, err
					}
				}
			}
			// Test results will be reset when new canary revision is observed
			return ctrl.Result{}, nil
		}

		// If the rollout's canaryRevision is different from what the job is labeled with, the rollout has changed
		// Delete the old job so a new one can be created for the new rollout
		if rollout.Status.CanaryStatus != nil &&
			rollout.Status.CanaryStatus.CanaryRevision != "" &&
			jobRevision != rollout.Status.CanaryStatus.CanaryRevision {

			log.Info("Rollout canaryRevision changed, deleting old job",
				"oldRevision", jobRevision,
				"newRevision", rollout.Status.CanaryStatus.CanaryRevision)
			if err := r.Delete(ctx, job, client.PropagationPolicy(metav1.DeletePropagationBackground)); err != nil && !errors.IsNotFound(err) {
				log.Error(err, "failed to delete old job")
				return ctrl.Result{}, err
			}
			// Reset status fields when new canary is observed
			rolloutTest.Status.JobName = ""
			rolloutTest.Status.Phase = rolloutv1alpha1.RolloutTestPhaseWaitingForStep
			rolloutTest.Status.RetryCount = 0
			rolloutTest.Status.ActivePods = 0
			rolloutTest.Status.SucceededPods = 0
			rolloutTest.Status.FailedPods = 0
			rolloutTest.Status.ObservedCanaryRevision = ""
			clearStaleConditions(&rolloutTest)
			if err := r.Status().Update(ctx, &rolloutTest); err != nil {
				log.Error(err, "failed to update status after canary change")
				return ctrl.Result{}, err
			}
			// Job deleted, will be recreated when rollout reaches target step
			return ctrl.Result{}, nil
		}

		// If Job exists and matches revision (or we can't tell), update status based on job
		// Job is being deleted (DeletionTimestamp set by background/foreground deletion).
		// The stepgate already patched the test to the correct terminal phase (Skipped or
		// WaitingForStep) before issuing the delete. Calling updateStatus here would
		// derive a new phase from the job's final Failed state and clobber that patch.
		if job.DeletionTimestamp != nil {
			return ctrl.Result{}, nil
		}
		return r.updateStatus(ctx, &rolloutTest, job)
	}

	// If Job does not exist, check if we should create one
	// First, if step has moved forward and test is in terminal state with Stalled=True, clear Stalled
	if rollout.Status.CurrentStepIndex != rolloutTest.Spec.StepIndex &&
		(rolloutTest.Status.Phase == rolloutv1alpha1.RolloutTestPhaseSucceeded ||
			rolloutTest.Status.Phase == rolloutv1alpha1.RolloutTestPhaseFailed) {
		stalledCondition := meta.FindStatusCondition(rolloutTest.Status.Conditions, rolloutv1alpha1.RolloutTestConditionStalled)
		if stalledCondition != nil && stalledCondition.Status == metav1.ConditionTrue {
			log.Info("Step advanced past terminal test, clearing Stalled condition",
				"currentStep", rollout.Status.CurrentStepIndex,
				"testStep", rolloutTest.Spec.StepIndex,
				"phase", rolloutTest.Status.Phase)
			meta.SetStatusCondition(&rolloutTest.Status.Conditions, metav1.Condition{
				Type:               rolloutv1alpha1.RolloutTestConditionReady,
				Status:             metav1.ConditionTrue,
				ObservedGeneration: rolloutTest.Generation,
				Reason:             reasonStepAdvanced,
				Message:            "Step moved forward, test result is final",
				LastTransitionTime: metav1.Now(),
			})
			meta.SetStatusCondition(&rolloutTest.Status.Conditions, metav1.Condition{
				Type:               rolloutv1alpha1.RolloutTestConditionStalled,
				Status:             metav1.ConditionFalse,
				ObservedGeneration: rolloutTest.Generation,
				Reason:             reasonStepAdvanced,
				Message:            "Step moved forward, test is no longer blocking progress",
				LastTransitionTime: metav1.Now(),
			})
			if err := r.Status().Update(ctx, &rolloutTest); err != nil {
				log.Error(err, "failed to clear Stalled condition after step advance (no job)")
				return ctrl.Result{}, err
			}
		}
	}

	// Now check if the canary revision has changed - if so, reset status
	currentRevision := ""
	if rollout.Status.CanaryStatus != nil {
		currentRevision = rollout.Status.CanaryStatus.CanaryRevision
	}

	// If canary revision changed since last observation, reset the test status
	if rolloutTest.Status.ObservedCanaryRevision != "" &&
		currentRevision != "" &&
		rolloutTest.Status.ObservedCanaryRevision != currentRevision {
		log.Info("Canary revision changed, resetting test status",
			"oldRevision", rolloutTest.Status.ObservedCanaryRevision,
			"newRevision", currentRevision)
		rolloutTest.Status.JobName = ""
		rolloutTest.Status.Phase = rolloutv1alpha1.RolloutTestPhaseWaitingForStep
		rolloutTest.Status.RetryCount = 0
		rolloutTest.Status.ActivePods = 0
		rolloutTest.Status.SucceededPods = 0
		rolloutTest.Status.FailedPods = 0
		rolloutTest.Status.ObservedCanaryRevision = ""
		// Clear conditions
		rolloutTest.Status.Conditions = []metav1.Condition{}
		if err := r.Status().Update(ctx, &rolloutTest); err != nil {
			log.Error(err, "failed to reset status after canary change")
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}

	// We trigger if CurrentStepIndex matches StepIndex AND canary is paused
	if rollout.Status.CurrentStepIndex == rolloutTest.Spec.StepIndex {
		// Check if rollout is stalled
		isStalled, stallReason := r.isRolloutStalled(&rollout)
		// Block job creation when kuberik bake has failed. Unlike the Stalled
		// condition, KuberikBakeHealthy=False does not use the retry/kstatus
		// machinery, so there is no stale-guard or phase cancellation needed —
		// just skip and requeue until bake is resolved or a new canary appears.
		if !isStalled && r.isBakeFailed(&rollout, attempt) {
			log.Info("Kuberik rollout bake failed, not creating Job", "step", rolloutTest.Spec.StepIndex)
			return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
		}
		// If stalled for any reason, don't create new jobs
		if isStalled {
			// Guard against acting on a stale Stalled condition: if a retry on
			// the linked Kuberik Rollout postdates the Stalled transition, the
			// stepgate is about to clear it. Acting now would cancel a test the
			// stepgate just reset to WaitingForStep (or about to). Requeue and
			// let stepgate's clear propagate.
			if attempt != nil {
				if stalledStaleForTry(&rollout, *attempt) {
					log.Info("Rollout is stalled by another attempt — waiting for stepgate to clear",
						"step", rolloutTest.Spec.StepIndex, "reason", stallReason)
					return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
				}
			} else if retryCutoff := r.lookupKuberikRetryCutoff(ctx, &rollout); stalledBefore(&rollout, retryCutoff) {
				log.Info("Rollout is stalled but stall predates retry — waiting for stepgate to clear",
					"step", rolloutTest.Spec.StepIndex, "reason", stallReason,
					"retryCutoff", retryCutoff.Format(time.RFC3339))
				return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
			}
			log.Info("Rollout is stalled, not creating Job", "step", rolloutTest.Spec.StepIndex, "reason", stallReason)
			// Only cancel active (Pending/Running) tests. WaitingForStep is the
			// parked state the stepgate uses to signal a retry reset — cancelling
			// it here would race with that reset and lose the re-run.
			if rolloutTest.Status.Phase != rolloutv1alpha1.RolloutTestPhaseCancelled &&
				rolloutTest.Status.Phase != rolloutv1alpha1.RolloutTestPhaseSucceeded &&
				rolloutTest.Status.Phase != rolloutv1alpha1.RolloutTestPhaseFailed &&
				rolloutTest.Status.Phase != rolloutv1alpha1.RolloutTestPhaseSkipped &&
				rolloutTest.Status.Phase != rolloutv1alpha1.RolloutTestPhaseWaitingForStep {
				rolloutTest.Status.Phase = rolloutv1alpha1.RolloutTestPhaseCancelled
				rolloutTest.Status.JobName = ""
				// Record the revision so the reset check at the top of the loop
				// fires when a new canary revision appears (no job was ever created
				// so ObservedCanaryRevision would otherwise stay empty and the reset
				// would never trigger).
				if currentRevision != "" {
					rolloutTest.Status.ObservedCanaryRevision = currentRevision
				}

				message := "Test job creation skipped because rollout is stalled"
				meta.SetStatusCondition(&rolloutTest.Status.Conditions, metav1.Condition{
					Type:               rolloutv1alpha1.RolloutTestConditionReady,
					Status:             metav1.ConditionTrue,
					ObservedGeneration: rolloutTest.Generation,
					Reason:             reasonJobCancelled,
					Message:            message,
					LastTransitionTime: metav1.Now(),
				})
				meta.SetStatusCondition(&rolloutTest.Status.Conditions, metav1.Condition{
					Type:               rolloutv1alpha1.RolloutTestConditionFailed,
					Status:             metav1.ConditionFalse,
					ObservedGeneration: rolloutTest.Generation,
					Reason:             reasonJobCancelled,
					Message:            message,
					LastTransitionTime: metav1.Now(),
				})
				meta.SetStatusCondition(&rolloutTest.Status.Conditions, metav1.Condition{
					Type:               rolloutv1alpha1.RolloutTestConditionStalled,
					Status:             metav1.ConditionFalse,
					ObservedGeneration: rolloutTest.Generation,
					Reason:             reasonJobCancelled,
					Message:            message,
					LastTransitionTime: metav1.Now(),
				})

				if err := r.Status().Update(ctx, &rolloutTest); err != nil {
					log.Error(err, "failed to update status")
					return ctrl.Result{}, err
				}
			}
			return ctrl.Result{}, nil
		}
		// Terminal phases don't auto-recreate jobs. Failed, Cancelled, Skipped,
		// and Succeeded tests stay put until either (a) a retry via the Kuberik
		// Rollout's retry annotation resets them to WaitingForStep / Skipped, or
		// (b) a new canary revision is observed (handled above). Without this
		// guard, stepgate's Skipped/reset patches race with a fresh job creation
		// here — the controller sees the old Cancelled phase and creates a new
		// job that eventually overwrites Skipped with Pending → Failed.
		if rolloutTest.Status.Phase == rolloutv1alpha1.RolloutTestPhaseFailed ||
			rolloutTest.Status.Phase == rolloutv1alpha1.RolloutTestPhaseCancelled ||
			rolloutTest.Status.Phase == rolloutv1alpha1.RolloutTestPhaseSkipped ||
			rolloutTest.Status.Phase == rolloutv1alpha1.RolloutTestPhaseSucceeded {
			log.Info("Test is in a terminal phase, not creating new Job",
				"step", rolloutTest.Spec.StepIndex,
				"phase", rolloutTest.Status.Phase)
			return ctrl.Result{}, nil
		}
		// Check if canary is in paused state before creating the job
		if !r.isCanaryPaused(&rollout) {
			log.Info("Rollout is at target step but canary is not paused, waiting", "step", rolloutTest.Spec.StepIndex)
			// Set phase to WaitingForStep
			rolloutTest.Status.Phase = rolloutv1alpha1.RolloutTestPhaseWaitingForStep
			rolloutTest.Status.JobName = ""
			rolloutTest.Status.RetryCount = 0
			rolloutTest.Status.ActivePods = 0
			rolloutTest.Status.SucceededPods = 0
			rolloutTest.Status.FailedPods = 0
			clearStaleConditions(&rolloutTest)
			if err := r.Status().Update(ctx, &rolloutTest); err != nil {
				log.Error(err, "failed to update status")
			}
			return ctrl.Result{}, nil
		}
		log.Info("Rollout is at target step and canary is paused, creating Job", "step", rolloutTest.Spec.StepIndex)
		// currentRevision already declared above
		return r.createJob(ctx, &rolloutTest, currentRevision, attempt)
	}

	// Not at the step yet - set phase to WaitingForStep
	if rollout.Status.CurrentStepIndex < rolloutTest.Spec.StepIndex {
		rolloutTest.Status.Phase = rolloutv1alpha1.RolloutTestPhaseWaitingForStep
		rolloutTest.Status.JobName = ""
		clearStaleConditions(&rolloutTest)
		if err := r.Status().Update(ctx, &rolloutTest); err != nil {
			log.Error(err, "failed to update status")
		}
	}
	return ctrl.Result{}, nil
}

// clearStaleConditions drops the Ready/Failed/Stalled conditions left over from a
// previous run. A test that is moved back to WaitingForStep has no job and no result,
// so it must not keep reporting Failed=True or Stalled=True (the kuberik health check
// reads them and would stay Unhealthy until the test is deleted by hand).
func clearStaleConditions(rt *rolloutv1alpha1.RolloutTest) {
	rt.Status.Conditions = []metav1.Condition{}
}

func (r *RolloutTestReconciler) createJob(ctx context.Context, rolloutTest *rolloutv1alpha1.RolloutTest, canaryRevision string, attempt *Try) (ctrl.Result, error) {
	labels := map[string]string{
		rolloutTestJobLabel: rolloutTest.Name,
	}
	if canaryRevision != "" {
		labels["rollout.kuberik.io/canary-revision"] = canaryRevision
	}

	if attempt != nil {
		// The Job carries the test's observedAttempt, which equals the current attempt here.
		for k, v := range tryLabels(observedTry(rolloutTest)) {
			labels[k] = v
		}
	}

	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: rolloutTest.Name + "-",
			Namespace:    rolloutTest.Namespace,
			Labels:       labels,
		},
		Spec: rolloutTest.Spec.JobTemplate,
	}

	if err := ctrl.SetControllerReference(rolloutTest, job, r.Scheme); err != nil {
		return ctrl.Result{}, err
	}

	if err := r.Create(ctx, job); err != nil {
		return ctrl.Result{}, err
	}

	// Update the RolloutTest status to record which canaryRevision this job is for
	rolloutTest.Status.ObservedCanaryRevision = canaryRevision
	rolloutTest.Status.JobName = job.Name
	rolloutTest.Status.Phase = rolloutv1alpha1.RolloutTestPhasePending
	rolloutTest.Status.RetryCount = 0
	rolloutTest.Status.ActivePods = 0
	rolloutTest.Status.SucceededPods = 0
	rolloutTest.Status.FailedPods = 0

	if err := r.Status().Update(ctx, rolloutTest); err != nil {
		return ctrl.Result{}, err
	}

	return ctrl.Result{}, nil
}

// isJobFailed checks if a Job has failed by examining its conditions
func (r *RolloutTestReconciler) isJobFailed(job *batchv1.Job) bool {
	for _, condition := range job.Status.Conditions {
		if condition.Type == batchv1.JobFailed && condition.Status == corev1.ConditionTrue {
			return true
		}
		if condition.Type == batchv1.JobFailureTarget && condition.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

// isJobSucceeded checks if a Job has succeeded by examining its conditions
func (r *RolloutTestReconciler) isJobSucceeded(job *batchv1.Job) bool {
	for _, condition := range job.Status.Conditions {
		if condition.Type == batchv1.JobComplete && condition.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

func (r *RolloutTestReconciler) updateStatus(ctx context.Context, rolloutTest *rolloutv1alpha1.RolloutTest, job *batchv1.Job) (ctrl.Result, error) {
	// Update job-related status fields
	rolloutTest.Status.JobName = job.Name
	rolloutTest.Status.ActivePods = job.Status.Active
	rolloutTest.Status.SucceededPods = job.Status.Succeeded
	rolloutTest.Status.FailedPods = job.Status.Failed

	// Calculate retry count from failed pods (each failed pod typically represents a retry)
	// For more accurate retry count, we could track this separately, but failed pods is a good approximation
	rolloutTest.Status.RetryCount = job.Status.Failed

	// Determine phase based on job status
	var phase rolloutv1alpha1.RolloutTestPhase
	var readyStatus metav1.ConditionStatus
	var reason, message string

	// Check if job has started (has start time)
	hasStarted := job.Status.StartTime != nil

	if r.isJobFailed(job) {
		phase = rolloutv1alpha1.RolloutTestPhaseFailed
		readyStatus = metav1.ConditionFalse
		reason = "JobFailed"
		message = "Test job failed"

		// Extract failure message from job conditions if available
		for _, condition := range job.Status.Conditions {
			if condition.Type == batchv1.JobFailed && condition.Status == corev1.ConditionTrue {
				if condition.Message != "" {
					message = condition.Message
				}
				if condition.Reason != "" {
					reason = condition.Reason
				}
				break
			}
		}
	} else if r.isJobSucceeded(job) {
		phase = rolloutv1alpha1.RolloutTestPhaseSucceeded
		readyStatus = metav1.ConditionTrue
		reason = "JobSucceeded"
		message = "Test job completed successfully"
	} else if hasStarted {
		// Job has started but not completed - it's running
		phase = rolloutv1alpha1.RolloutTestPhaseRunning
		readyStatus = metav1.ConditionFalse
		reason = "JobInProgress"
		message = "Test job is running"
	} else {
		// Job exists but hasn't started yet - it's pending
		phase = rolloutv1alpha1.RolloutTestPhasePending
		readyStatus = metav1.ConditionFalse
		reason = "JobPending"
		message = "Test job is pending"
	}

	rolloutTest.Status.Phase = phase

	// Update conditions
	meta.SetStatusCondition(&rolloutTest.Status.Conditions, metav1.Condition{
		Type:               rolloutv1alpha1.RolloutTestConditionReady,
		Status:             readyStatus,
		ObservedGeneration: rolloutTest.Generation,
		Reason:             reason,
		Message:            message,
		LastTransitionTime: metav1.Now(),
	})

	if phase == rolloutv1alpha1.RolloutTestPhaseFailed {
		meta.SetStatusCondition(&rolloutTest.Status.Conditions, metav1.Condition{
			Type:               rolloutv1alpha1.RolloutTestConditionFailed,
			Status:             metav1.ConditionTrue,
			ObservedGeneration: rolloutTest.Generation,
			Reason:             reason,
			Message:            message,
			LastTransitionTime: metav1.Now(),
		})
		meta.SetStatusCondition(&rolloutTest.Status.Conditions, metav1.Condition{
			Type:               rolloutv1alpha1.RolloutTestConditionStalled,
			Status:             metav1.ConditionTrue,
			ObservedGeneration: rolloutTest.Generation,
			Reason:             reason,
			Message:            message,
			LastTransitionTime: metav1.Now(),
		})
	} else {
		meta.SetStatusCondition(&rolloutTest.Status.Conditions, metav1.Condition{
			Type:               rolloutv1alpha1.RolloutTestConditionFailed,
			Status:             metav1.ConditionFalse,
			ObservedGeneration: rolloutTest.Generation,
			Reason:             reason,
			Message:            message,
			LastTransitionTime: metav1.Now(),
		})
		meta.SetStatusCondition(&rolloutTest.Status.Conditions, metav1.Condition{
			Type:               rolloutv1alpha1.RolloutTestConditionStalled,
			Status:             metav1.ConditionFalse,
			ObservedGeneration: rolloutTest.Generation,
			Reason:             reason,
			Message:            message,
			LastTransitionTime: metav1.Now(),
		})
	}

	// Ensure ObservedCanaryRevision matches the Job's revision.
	// This handles cases where createJob created the job but failed to update the status.
	if _, ok := job.Labels[AttemptLabel]; ok {
		// Only a Job of the test's own attempt gets here (Reconcile drops the others).
		jt := labelTry(job.Labels)
		rolloutTest.Status.ObservedAttempt, rolloutTest.Status.ObservedDeployment = jt.Attempt, jt.Deployment
	}
	if revision, ok := job.Labels["rollout.kuberik.io/canary-revision"]; ok {
		rolloutTest.Status.ObservedCanaryRevision = revision
	}

	if err := r.Status().Update(ctx, rolloutTest); err != nil {
		return ctrl.Result{}, err
	}

	return ctrl.Result{}, nil
}

// isCanaryPaused checks if the canary is in a paused state
func (r *RolloutTestReconciler) isCanaryPaused(rollout *kruiserolloutv1beta1.Rollout) bool {
	if rollout.Status.CanaryStatus == nil {
		return false
	}
	// Check if currentStepState indicates paused state
	// Common values: "StepPaused", "Paused", etc.
	state := rollout.Status.CanaryStatus.CurrentStepState
	return state == kruiserolloutv1beta1.CanaryStepStatePaused || state == "Paused"
}

// lookupKuberikRetryCutoff returns LastRetryTimestamp from the
// linked kuberik Rollout, or nil when the linkage is missing or no retry
// has been recorded. Errors are logged at debug level and swallowed — the
// stale-Stalled guard is a best-effort safeguard, so a lookup failure means we
// fall through to the conservative default (treat Stalled as fresh).
//
// This is a read-only check: the kuberik Rollout pointer is intentionally
// dropped because the test reconciler observes the retry but does not act on it
// (and therefore must not clear the mode annotation — that is the stepgate's job).
func (r *RolloutTestReconciler) lookupKuberikRetryCutoff(ctx context.Context, rollout *kruiserolloutv1beta1.Rollout) *metav1.Time {
	_, cutoff, _, err := lookupKuberikRetryContext(ctx, r.Client, rollout, func(ctx context.Context, k *kustomizev1.Kustomization) (*kuberikrolloutv1alpha1.Rollout, error) {
		return kuberikRetryResolver(ctx, r.Client, k)
	})
	if err != nil {
		logf.FromContext(ctx).V(5).Info("failed to read kuberik retry context", "error", err)
		return nil
	}
	return cutoff
}

// isBakeFailed returns true when the stepgate has set KuberikBakeHealthy=False on
// the Kruise Rollout, meaning the kuberik Rollout's bake period has failed and
// canary progression is blocked. Unlike the Stalled condition, KuberikBakeHealthy=False
// does not trigger kstatus retry machinery — it is observability-only, so we check
// it explicitly here instead of relying on isRolloutStalled.
func (r *RolloutTestReconciler) isBakeFailed(rollout *kruiserolloutv1beta1.Rollout, attempt *Try) bool {
	for _, condition := range rollout.Status.Conditions {
		if condition.Type == kruiserolloutv1beta1.RolloutConditionType("KuberikBakeHealthy") &&
			condition.Status == corev1.ConditionFalse {
			if attempt != nil && staleForTry(condition.Message, *attempt) {
				return false
			}
			return true
		}
	}
	return false
}

// isRolloutStalled checks if the rollout is in a stalled state
// isRolloutStalled checks if the rollout is in a stalled state and returns the reason
func (r *RolloutTestReconciler) isRolloutStalled(rollout *kruiserolloutv1beta1.Rollout) (bool, string) {
	if rollout.Status.Conditions == nil {
		return false, ""
	}
	for _, condition := range rollout.Status.Conditions {
		if condition.Type == kruiserolloutv1beta1.RolloutConditionType("Stalled") && condition.Status == corev1.ConditionTrue {
			return true, condition.Reason
		}
	}
	return false, ""
}

// SetupWithManager sets up the controller with the Manager.
func (r *RolloutTestReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&rolloutv1alpha1.RolloutTest{}).
		Named("rollouttest").
		Owns(&batchv1.Job{}).
		Watches(
			&kruiserolloutv1beta1.Rollout{},
			handler.EnqueueRequestsFromMapFunc(r.findRolloutTestsForRollout),
		).
		// A test runs per attempt: history[0].attempt of the kuberik Rollout is its input,
		// and a retry changes nothing else this controller watches. The step gate happens
		// to write to the Kruise Rollout when an attempt starts, which used to wake the
		// tests by accident (wakeup_test.go: the controller alone never heard a retry).
		Watches(
			&kuberikrolloutv1alpha1.Rollout{},
			handler.EnqueueRequestsFromMapFunc(r.findRolloutTestsForKuberikRollout),
			builder.WithPredicates(predicate.Funcs{UpdateFunc: attemptOrRetryModeChanged}),
		).
		Complete(r)
}

// attemptOrRetryModeChanged is true when a kuberik Rollout update changed what a test
// reads of it: the attempt, or the retry-mode annotation.
func attemptOrRetryModeChanged(e event.UpdateEvent) bool {
	o, ok1 := e.ObjectOld.(*kuberikrolloutv1alpha1.Rollout)
	n, ok2 := e.ObjectNew.(*kuberikrolloutv1alpha1.Rollout)
	if !ok1 || !ok2 {
		return true
	}
	oa, _ := currentTry(o)
	na, _ := currentTry(n)
	return oa != na || o.Annotations[rolloutv1alpha1.RetryModeAnnotation] != n.Annotations[rolloutv1alpha1.RetryModeAnnotation]
}

// findRolloutTestsForKuberikRollout maps a kuberik Rollout to the RolloutTests of the
// Kruise Rollouts it manages (the same linkage the step gate uses).
func (r *RolloutTestReconciler) findRolloutTestsForKuberikRollout(ctx context.Context, o client.Object) []reconcile.Request {
	gate := &RolloutStepGateReconciler{Client: r.Client, Scheme: r.Scheme}
	reqs := gate.findKruiseRolloutsForKuberikRollout(ctx, o)
	out := make([]reconcile.Request, 0, len(reqs))
	for _, req := range reqs {
		out = append(out, r.findRolloutTestsForRollout(ctx, &kruiserolloutv1beta1.Rollout{
			ObjectMeta: metav1.ObjectMeta{Name: req.Name, Namespace: req.Namespace}})...)
	}
	return out
}

func (r *RolloutTestReconciler) findRolloutTestsForRollout(ctx context.Context, o client.Object) []reconcile.Request {
	rollout := o.(*kruiserolloutv1beta1.Rollout)

	var rolloutTests rolloutv1alpha1.RolloutTestList
	if err := r.List(ctx, &rolloutTests, client.InNamespace(rollout.Namespace)); err != nil {
		return []reconcile.Request{}
	}

	var requests []reconcile.Request
	for _, rt := range rolloutTests.Items {
		if rt.Spec.RolloutName == rollout.Name {
			requests = append(requests, reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      rt.Name,
					Namespace: rt.Namespace,
				},
			})
		}
	}
	return requests
}

// resetForAttempt moves a test whose observedAttempt differs from the current
// attempt back to WaitingForStep for the new attempt, in one status write that
// also records the attempt, and deletes its Jobs. The label that publishes the
// attempt follows the status write, so the engine never sees a current label on a
// result of an older attempt.
func (r *RolloutTestReconciler) resetForAttempt(ctx context.Context, rolloutTest *rolloutv1alpha1.RolloutTest, jobs []batchv1.Job, attempt Try, skip bool, kr *kuberikrolloutv1alpha1.Rollout) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	log.Info("Try changed, resetting test", "observedTry", observedTry(rolloutTest).String(), "try", attempt.String())
	rolloutTest.Status.JobName = ""
	rolloutTest.Status.Phase = rolloutv1alpha1.RolloutTestPhaseWaitingForStep
	rolloutTest.Status.RetryCount = 0
	rolloutTest.Status.ActivePods = 0
	rolloutTest.Status.SucceededPods = 0
	rolloutTest.Status.FailedPods = 0
	rolloutTest.Status.ObservedCanaryRevision = ""
	rolloutTest.Status.ObservedAttempt, rolloutTest.Status.ObservedDeployment = attempt.Attempt, attempt.Deployment
	clearStaleConditions(rolloutTest)
	// Skip mode asks for a retry: a new deployment (attempt 1) is never one.
	if skip && attempt.Attempt > 1 {
		// The mode applied to the bump to this attempt, so the attempt it was seen
		// at is at most the one before. Record that now, in case the gate has not
		// seen the mode yet; the gate then clears it once all tests are skipped.
		if err := recordRetryModeSeen(ctx, r.Client, kr, Try{attempt.Deployment, attempt.Attempt - 1}, false); err != nil {
			return ctrl.Result{}, err
		}
		// The retry that bumped the attempt asked to skip tests: this attempt's
		// tests count as passed and are not rerun.
		rolloutTest.Status.Phase = rolloutv1alpha1.RolloutTestPhaseSkipped
		msg := "Test skipped via retry annotation (mode=skip)"
		for _, t := range []struct {
			typ    string
			status metav1.ConditionStatus
		}{
			{rolloutv1alpha1.RolloutTestConditionReady, metav1.ConditionTrue},
			{rolloutv1alpha1.RolloutTestConditionFailed, metav1.ConditionFalse},
			{rolloutv1alpha1.RolloutTestConditionStalled, metav1.ConditionFalse},
		} {
			meta.SetStatusCondition(&rolloutTest.Status.Conditions, metav1.Condition{
				Type: t.typ, Status: t.status, ObservedGeneration: rolloutTest.Generation,
				Reason: reasonTestSkipped, Message: msg, LastTransitionTime: metav1.Now(),
			})
		}
	}
	if err := r.Status().Update(ctx, rolloutTest); err != nil {
		return ctrl.Result{}, err
	}
	for i := range jobs {
		if err := r.Delete(ctx, &jobs[i], client.PropagationPolicy(metav1.DeletePropagationBackground)); err != nil && !errors.IsNotFound(err) {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{}, r.setAttemptLabel(ctx, rolloutTest, attempt)
}

// setAttemptLabel puts the attempt on the RolloutTest object (merge patch, labels only).
func (r *RolloutTestReconciler) setAttemptLabel(ctx context.Context, rolloutTest *rolloutv1alpha1.RolloutTest, attempt Try) error {
	patch := client.MergeFrom(rolloutTest.DeepCopy())
	if rolloutTest.Labels == nil {
		rolloutTest.Labels = map[string]string{}
	}
	for k, v := range tryLabels(attempt) {
		rolloutTest.Labels[k] = v
	}
	return r.Patch(ctx, rolloutTest, patch)
}
