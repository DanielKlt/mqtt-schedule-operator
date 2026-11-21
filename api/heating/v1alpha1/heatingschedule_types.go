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

// HeatingMode is the TRV system_mode the operator sets alongside the schedule.
// +kubebuilder:validation:Enum=auto;heat;off
type HeatingMode string

const (
	// ModeAuto lets the TRV follow its weekly schedule.
	ModeAuto HeatingMode = "auto"
	// ModeHeat holds the TRV at its manual setpoint and ignores the schedule.
	ModeHeat HeatingMode = "heat"
	// ModeOff closes the valve (frost protection only).
	ModeOff HeatingMode = "off"
)

// HeatingRule raises (or lowers) the temperature on the given days between From and To.
// Outside all rules the schedule falls back to spec.defaultTemperature.
type HeatingRule struct {
	// days the rule applies to.
	// +kubebuilder:validation:MinItems=1
	// +listType=set
	Days []Weekday `json:"days"`

	// from is the start time in 24h "HH:MM" format (TRV local time).
	// +kubebuilder:validation:Pattern=`^([01][0-9]|2[0-3]):[0-5][0-9]$`
	From string `json:"from"`

	// to is the end time in 24h "HH:MM" format; "24:00" means end of day. Must be after from.
	// +kubebuilder:validation:Pattern=`^(([01][0-9]|2[0-3]):[0-5][0-9]|24:00)$`
	To string `json:"to"`

	// temperature in °C, 4–35 in 0.5 steps.
	// +kubebuilder:validation:Minimum=4
	// +kubebuilder:validation:Maximum=35
	Temperature float64 `json:"temperature"`
}

// HeatingScheduleSpec defines the desired weekly heating schedule for a set of TRVs.
// The schedule is written into each TRV's own weekly schedule, so it keeps running
// even when the cluster, MQTT broker or zigbee2mqtt is down.
type HeatingScheduleSpec struct {
	// devices are zigbee2mqtt friendly names of the TRVs, e.g. "living_room/heater".
	// +kubebuilder:validation:MinItems=1
	// +listType=set
	Devices []string `json:"devices"`

	// defaultTemperature in °C applies whenever no rule is active.
	// +kubebuilder:validation:Minimum=4
	// +kubebuilder:validation:Maximum=35
	DefaultTemperature float64 `json:"defaultTemperature"`

	// rules that override the default temperature. Rules on the same day must not overlap.
	// Each day supports at most 6 temperature changes (a TRVZB limit), including 00:00.
	// +optional
	Rules []HeatingRule `json:"rules,omitempty"`

	// mode is the TRV system_mode. Only "auto" follows the schedule.
	// +kubebuilder:default=auto
	// +optional
	Mode HeatingMode `json:"mode,omitempty"`

	// suspend stops the operator from writing to the devices; their current schedule stays as is.
	// +optional
	Suspend bool `json:"suspend,omitempty"`

	// pausedUntil is a temporary manual override, set e.g. by the chat service after a manual
	// temperature change. Until this time the operator writes nothing to the devices (so a manual
	// "heat" mode and setpoint are kept); afterwards it re-applies the schedule and mode once.
	// A time in the past has no effect; the operator removes the field once the pause is over.
	// +optional
	PausedUntil *metav1.Time `json:"pausedUntil,omitempty"`
}

// DeviceStatus reports what the operator last saw from one TRV.
type DeviceStatus struct {
	// name is the zigbee2mqtt friendly name.
	Name string `json:"name"`

	// inSync is true when the schedule reported by the device matches the desired one.
	// It stays false until the device has reported its state at least once.
	InSync bool `json:"inSync"`

	// lastSeen is when the device last published its state.
	// +optional
	LastSeen *metav1.Time `json:"lastSeen,omitempty"`
}

// HeatingScheduleStatus defines the observed state of HeatingSchedule.
type HeatingScheduleStatus struct {
	// observedGeneration is the spec generation last written to the devices.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// lastAppliedTime is when the schedule was last published to the devices.
	// +optional
	LastAppliedTime *metav1.Time `json:"lastAppliedTime,omitempty"`

	// schedule is the computed TRV schedule per weekday, e.g. monday: "00:00/17 06:30/21 08:00/17".
	// +optional
	Schedule map[string]string `json:"schedule,omitempty"`

	// devices reports the sync state of each TRV.
	// +listType=map
	// +listMapKey=name
	// +optional
	Devices []DeviceStatus `json:"devices,omitempty"`

	// conditions represent the current state of the HeatingSchedule resource.
	// "Ready" is True once the schedule is valid and has been published to every device.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=hs
// +kubebuilder:printcolumn:name="Devices",type=string,JSONPath=`.spec.devices`
// +kubebuilder:printcolumn:name="Mode",type=string,JSONPath=`.spec.mode`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Paused Until",type=string,JSONPath=`.spec.pausedUntil`
// +kubebuilder:printcolumn:name="Last Applied",type=date,JSONPath=`.status.lastAppliedTime`

// HeatingSchedule is the Schema for the heatingschedules API
type HeatingSchedule struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of HeatingSchedule
	// +required
	Spec HeatingScheduleSpec `json:"spec"`

	// status defines the observed state of HeatingSchedule
	// +optional
	Status HeatingScheduleStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// HeatingScheduleList contains a list of HeatingSchedule
type HeatingScheduleList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []HeatingSchedule `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &HeatingSchedule{}, &HeatingScheduleList{})
		return nil
	})
}
