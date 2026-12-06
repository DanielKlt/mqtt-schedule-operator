/*
Copyright 2026.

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
	"k8s.io/apimachinery/pkg/runtime"
)

// Weekday is a day of the week in its three-letter English form.
// +kubebuilder:validation:Enum=Mon;Tue;Wed;Thu;Fri;Sat;Sun
type Weekday string

// PlugState is the zigbee2mqtt "state" of a switchable plug.
// +kubebuilder:validation:Enum=ON;OFF
type PlugState string

const (
	// StateOn switches the plug on.
	StateOn PlugState = "ON"
	// StateOff switches the plug off.
	StateOff PlugState = "OFF"
)

// PlugRule sets the plug to State on the given days between From and To.
// Outside all rules the plug is in spec.defaultState.
type PlugRule struct {
	// days the rule applies to.
	// +kubebuilder:validation:MinItems=1
	// +listType=set
	Days []Weekday `json:"days"`

	// from is the start time in 24h "HH:MM" format (spec.timeZone).
	// +kubebuilder:validation:Pattern=`^([01][0-9]|2[0-3]):[0-5][0-9]$`
	From string `json:"from"`

	// to is the end time in 24h "HH:MM" format; "24:00" means end of day. Must be after from;
	// split rules that cross midnight.
	// +kubebuilder:validation:Pattern=`^(([01][0-9]|2[0-3]):[0-5][0-9]|24:00)$`
	To string `json:"to"`

	// state of the plug during the rule.
	// +kubebuilder:default=ON
	// +optional
	State PlugState `json:"state,omitempty"`
}

// PlugScheduleSpec defines when a set of plugs is switched on and off.
// Plugs such as the SONOFF S60ZBTPF cannot store a schedule, so the operator publishes
// {"state": "ON"|"OFF"} at every switching time; while the cluster is down nothing switches.
// The operator only switches at those times (and after spec changes or a pause): switching a
// plug by hand or with its button holds until the next switching time.
type PlugScheduleSpec struct {
	// devices are zigbee2mqtt friendly names of the plugs, e.g. "office_room/plug/daniel".
	// +kubebuilder:validation:MinItems=1
	// +listType=set
	Devices []string `json:"devices"`

	// defaultState applies whenever no rule is active.
	// +kubebuilder:default=OFF
	// +optional
	DefaultState PlugState `json:"defaultState,omitempty"`

	// rules that override the default state. Rules on the same day must not overlap.
	// +optional
	Rules []PlugRule `json:"rules,omitempty"`

	// timeZone of the rule times (IANA name).
	// +kubebuilder:default="Europe/Berlin"
	// +optional
	TimeZone string `json:"timeZone,omitempty"`

	// suspend stops the operator from switching the devices.
	// +optional
	Suspend bool `json:"suspend,omitempty"`

	// offOnly makes the operator only ever switch the plugs off: switching on is left to people
	// (button, Home Assistant, chat). status.nextState/nextTransitionTime then name the next switch-off.
	// +optional
	OffOnly bool `json:"offOnly,omitempty"`

	// pausedUntil is a temporary manual override, set e.g. by the chat service after a manual
	// switch. Until this time the operator switches nothing; afterwards it sets the state the
	// schedule wants at that time once and removes the field. A time in the past has no effect.
	// +optional
	PausedUntil *metav1.Time `json:"pausedUntil,omitempty"`
}

// PlugDeviceStatus reports what the operator last saw from one plug.
type PlugDeviceStatus struct {
	// name is the zigbee2mqtt friendly name.
	Name string `json:"name"`

	// state is the state the plug last reported.
	// +optional
	State PlugState `json:"state,omitempty"`

	// inSync is true when the reported state matches status.desiredState.
	// It stays false until the plug has reported its state at least once.
	InSync bool `json:"inSync"`

	// lastSeen is when the plug last published its state.
	// +optional
	LastSeen *metav1.Time `json:"lastSeen,omitempty"`
}

// PlugScheduleStatus defines the observed state of PlugSchedule.
type PlugScheduleStatus struct {
	// observedGeneration is the spec generation last applied to the devices.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// lastAppliedTime is when a state was last published to the devices.
	// +optional
	LastAppliedTime *metav1.Time `json:"lastAppliedTime,omitempty"`

	// desiredState is the state the schedule wants right now (ignoring a pause).
	// +optional
	DesiredState PlugState `json:"desiredState,omitempty"`

	// nextTransitionTime is when the schedule switches next; empty if it never switches.
	// The chat service pauses until this time for a manual switch without a duration.
	// +optional
	NextTransitionTime *metav1.Time `json:"nextTransitionTime,omitempty"`

	// nextState is the state from nextTransitionTime on.
	// +optional
	NextState PlugState `json:"nextState,omitempty"`

	// devices reports the state of each plug.
	// +listType=map
	// +listMapKey=name
	// +optional
	Devices []PlugDeviceStatus `json:"devices,omitempty"`

	// conditions represent the current state of the PlugSchedule resource.
	// "Ready" is True once the schedule is valid and is being applied (False while paused or suspended).
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=ps
// +kubebuilder:printcolumn:name="Devices",type=string,JSONPath=`.spec.devices`
// +kubebuilder:printcolumn:name="Desired",type=string,JSONPath=`.status.desiredState`
// +kubebuilder:printcolumn:name="Next",type=string,JSONPath=`.status.nextState`
// +kubebuilder:printcolumn:name="Next At",type=string,JSONPath=`.status.nextTransitionTime`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Paused Until",type=string,JSONPath=`.spec.pausedUntil`

// PlugSchedule is the Schema for the plugschedules API
type PlugSchedule struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of PlugSchedule
	// +required
	Spec PlugScheduleSpec `json:"spec"`

	// status defines the observed state of PlugSchedule
	// +optional
	Status PlugScheduleStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// PlugScheduleList contains a list of PlugSchedule
type PlugScheduleList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []PlugSchedule `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &PlugSchedule{}, &PlugScheduleList{})
		return nil
	})
}
