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

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	kuberikrolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
)

// Labels the controller puts on the objects it generates for a RolloutStepCheck, next to the
// RolloutStepCheck's own labels and annotations (copied like every producer's). The three are
// the controller's and a user label of the same key cannot override them.
const (
	// StepCheckLabel is the marker: the generated objects carry it, valued with the
	// RolloutStepCheck's name.
	StepCheckLabel = "rollout.kuberik.io/step-check"
	// StepCheckRolloutLabel is the Kruise Rollout the step check gates.
	StepCheckRolloutLabel = "rollout.kuberik.io/step-check-rollout"
	// StepCheckIndexLabel is the 1-based canary step it gates.
	StepCheckIndexLabel = "rollout.kuberik.io/step-check-step"
)

// Condition types and reasons of a RolloutStepCheck.
const (
	// StepCheckReady is True once the generated HealthCheck exists for a resolvable step.
	StepCheckReady = "Ready"

	ReasonStepCheckReady          = "HealthCheckReady"
	ReasonNameConflict            = "NameConflict"
	ReasonRolloutNotFound         = "RolloutNotFound"
	ReasonStepOutOfRange          = "StepOutOfRange"
	ReasonWorkloadSelectorUnknown = "WorkloadSelectorUnknown"
)

// RolloutStepCheckSpec defines the desired state of RolloutStepCheck: the health of the
// canary pods of one step of a Kruise Rollout, checked while the step runs.
type RolloutStepCheckSpec struct {
	// RolloutName is the Kruise Rollout (same namespace) whose step this checks, as
	// RolloutTest.spec.rolloutName.
	// +kubebuilder:validation:MinLength=1
	RolloutName string `json:"rolloutName"`

	// StepIndex is the 1-based canary step, as RolloutTest.spec.stepIndex.
	// +kubebuilder:validation:Minimum=1
	StepIndex int32 `json:"stepIndex"`

	// Bake is how long the pods of the step must have been healthy before the step may
	// continue, and the timeout around that. It is copied to the generated HealthCheck.
	// +optional
	Bake *kuberikrolloutv1alpha1.BakeSpec `json:"bake,omitempty"`
}

// RolloutStepCheckStatus defines the observed state of RolloutStepCheck.
type RolloutStepCheckStatus struct {
	// HealthCheckName is the HealthCheck generated for this step check (same namespace).
	// +optional
	HealthCheckName string `json:"healthCheckName,omitempty"`

	// Conditions of the RolloutStepCheck. Ready is True when the HealthCheck exists and
	// matches the spec; otherwise its reason is one of NameConflict, RolloutNotFound,
	// StepOutOfRange, WorkloadSelectorUnknown. The step gate stalls the step with the
	// reason while Ready is False: a step check that cannot be generated never lets a
	// step pass.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Rollout",type=string,JSONPath=`.spec.rolloutName`
// +kubebuilder:printcolumn:name="Step",type=integer,JSONPath=`.spec.stepIndex`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=='Ready')].status`

// RolloutStepCheck is the Schema for the rolloutstepchecks API
type RolloutStepCheck struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of RolloutStepCheck
	// +required
	Spec RolloutStepCheckSpec `json:"spec"`

	// status defines the observed state of RolloutStepCheck
	// +optional
	Status RolloutStepCheckStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// RolloutStepCheckList contains a list of RolloutStepCheck
type RolloutStepCheckList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []RolloutStepCheck `json:"items"`
}

func init() {
	register(&RolloutStepCheck{}, &RolloutStepCheckList{})
}
