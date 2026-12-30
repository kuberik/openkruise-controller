package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	rolloutv1alpha1 "github.com/kuberik/openkruise-controller/api/v1alpha1"

	kuberikrolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
	kruiserolloutv1beta1 "github.com/openkruise/kruise-rollout-api/rollouts/v1beta1"
)

// AttemptLabel and DeploymentLabel are the labels on the Jobs a RolloutTest runs and on the RolloutTest
// itself, with the TRY of the kuberik Rollout the run is for: history[0].attempt (the try of that
// deployment: 1 at the deploy, raised by each retry) and history[0].id (the deployment). Nothing in
// rollout-controller reads them; the gate and the RolloutTest controller compare the PAIR by equality.
const (
	AttemptLabel    = "rollout.kuberik.io/attempt"
	DeploymentLabel = "rollout.kuberik.io/deployment"
)

// Try identifies one try of the kuberik Rollout: its deployment (history[0].id) and the attempt of that
// deployment (history[0].attempt). Attempt alone is not enough (every deployment starts at 1); tries are
// ordered lexicographically on (Deployment, Attempt).
type Try struct{ Deployment, Attempt int64 }

// Less says whether t is an earlier try than o: an earlier deployment, or the same one and a lower attempt.
func (t Try) Less(o Try) bool {
	return t.Deployment < o.Deployment || (t.Deployment == o.Deployment && t.Attempt < o.Attempt)
}

// String is "<deployment>.<attempt>": the form used in annotations and log lines.
func (t Try) String() string { return fmt.Sprintf("%d.%d", t.Deployment, t.Attempt) }

// parseTry reads String's form.
func parseTry(v string) (Try, bool) {
	d, a, found := strings.Cut(v, ".")
	if !found {
		return Try{}, false
	}
	dn, err1 := strconv.ParseInt(d, 10, 64)
	an, err2 := strconv.ParseInt(a, 10, 64)
	return Try{dn, an}, err1 == nil && err2 == nil
}

var attemptMarkerRe = regexp.MustCompile(`\(deployment (\d+) attempt (\d+)\)`)

// attemptMarker is written into the Stalled and KuberikBakeHealthy messages so a reader can tell which
// try wrote them, by equality of the pair.
func attemptMarker(t Try) string {
	return fmt.Sprintf("(deployment %d attempt %d)", t.Deployment, t.Attempt)
}

// tryOfMessage returns the try a condition message was written for; a message without a marker (one
// written before the markers existed) has none.
func tryOfMessage(msg string) (Try, bool) {
	m := attemptMarkerRe.FindStringSubmatch(msg)
	if m == nil {
		return Try{}, false
	}
	d, err1 := strconv.ParseInt(m[1], 10, 64)
	a, err2 := strconv.ParseInt(m[2], 10, 64)
	return Try{d, a}, err1 == nil && err2 == nil
}

// tryLabels are the label values of a try.
func tryLabels(t Try) map[string]string {
	return map[string]string{AttemptLabel: strconv.FormatInt(t.Attempt, 10), DeploymentLabel: strconv.FormatInt(t.Deployment, 10)}
}

// labelTry is the try a labelled object carries; no labels mean (0, 0), which is earlier than any try of a
// Rollout with history: the Jobs and RolloutTests created before these labels existed are treated as old.
func labelTry(labels map[string]string) Try {
	a, _ := strconv.ParseInt(labels[AttemptLabel], 10, 64)
	d, _ := strconv.ParseInt(labels[DeploymentLabel], 10, 64)
	return Try{d, a}
}

// observedTry is the try a RolloutTest was last reset or run for.
func observedTry(rt *rolloutv1alpha1.RolloutTest) Try {
	return Try{rt.Status.ObservedDeployment, rt.Status.ObservedAttempt}
}

// currentTry is the pair (history[0].id, history[0].attempt) of the kuberik Rollout. It reports false when
// the kuberik Rollout has no history, or when it has not written an attempt yet (attempt 0, a Rollout from
// before the counter): the pre-attempt behaviour applies to it.
func currentTry(kr *kuberikrolloutv1alpha1.Rollout) (Try, bool) {
	if kr == nil || len(kr.Status.History) == 0 || kr.Status.History[0].Attempt == 0 {
		return Try{}, false
	}
	h := kr.Status.History[0]
	var id int64
	if h.ID != nil {
		id = *h.ID
	}
	return Try{id, h.Attempt}, true
}

// staleForTry reports whether a Stalled/KuberikBakeHealthy condition of the Kruise Rollout was written for a
// try other than the current one. A message without a marker (one the gate did not write) is never stale.
func staleForTry(msg string, t Try) bool {
	n, ok := tryOfMessage(msg)
	return ok && n != t
}

// stalledStaleForTry is staleForTry for the Stalled condition when it is True.
func stalledStaleForTry(rollout *kruiserolloutv1beta1.Rollout, t Try) bool {
	for _, c := range rollout.Status.Conditions {
		if c.Type == kruiserolloutv1beta1.RolloutConditionType("Stalled") && c.Status == corev1.ConditionTrue {
			return staleForTry(c.Message, t)
		}
	}
	return false
}

// retryModeSeenAnnotation records, on the kuberik Rollout, the try that was current when the retry-mode
// annotation was first seen. The mode applies to the next try after that one (a retry), so it may be cleared
// only once every RolloutTest is Skipped at a try later than the recorded one.
const retryModeSeenAnnotation = "internal.rollout.kuberik.io/retry-mode-seen-attempt"

// retryModeSeenTry reads the recorded try.
func retryModeSeenTry(kr *kuberikrolloutv1alpha1.Rollout) (Try, bool) {
	v, ok := kr.Annotations[retryModeSeenAnnotation]
	if !ok {
		return Try{}, false
	}
	return parseTry(v)
}

// recordRetryModeSeen sets the seen try with a merge patch (annotations only). With onlyIfAbsent it leaves
// an existing record alone; otherwise it lowers the record to t when the existing one is later, never raises it.
func recordRetryModeSeen(ctx context.Context, c client.Client, kr *kuberikrolloutv1alpha1.Rollout, t Try, onlyIfAbsent bool) error {
	if cur, ok := retryModeSeenTry(kr); ok && (onlyIfAbsent || !t.Less(cur)) {
		return nil
	}
	patch, _ := json.Marshal(map[string]any{metadataKey: map[string]any{"annotations": map[string]string{retryModeSeenAnnotation: t.String()}}})
	return c.Patch(ctx, kr, client.RawPatch(types.MergePatchType, patch))
}

// clearRetryMode removes the retry-mode annotation and its seen record.
func clearRetryMode(ctx context.Context, c client.Client, kr *kuberikrolloutv1alpha1.Rollout) error {
	m := map[string]any{}
	if _, ok := kr.Annotations[rolloutv1alpha1.RetryModeAnnotation]; ok {
		m[rolloutv1alpha1.RetryModeAnnotation] = nil
	}
	if _, ok := kr.Annotations[retryModeSeenAnnotation]; ok {
		m[retryModeSeenAnnotation] = nil
	}
	if len(m) == 0 {
		return nil
	}
	patch, _ := json.Marshal(map[string]any{metadataKey: map[string]any{"annotations": m}})
	return c.Patch(ctx, kr, client.RawPatch(types.MergePatchType, patch))
}

// Names the controllers write more than once.
const (
	metadataKey             = "metadata"
	podKind                 = "Pod"
	reasonRolloutTestFailed = "RolloutTestFailed"
)
