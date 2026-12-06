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

package heating

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	heatingv1alpha1 "github.com/danielklt/mqtt-schedule-operator/api/heating/v1alpha1"
	"github.com/danielklt/mqtt-schedule-operator/internal/mqtt"
	"github.com/danielklt/mqtt-schedule-operator/internal/schedule"
)

// fakeDevices records published payloads and returns canned device states.
type fakeDevices struct {
	published map[string][]map[string]any
	states    map[string]mqtt.DeviceState
}

func newFakeDevices() *fakeDevices {
	return &fakeDevices{published: map[string][]map[string]any{}, states: map[string]mqtt.DeviceState{}}
}

func (f *fakeDevices) SetDevice(device string, payload map[string]any) error {
	f.published[device] = append(f.published[device], payload)
	return nil
}

func (f *fakeDevices) State(device string) (mqtt.DeviceState, bool) {
	s, ok := f.states[device]
	return s, ok
}

var _ = Describe("HeatingSchedule Controller", func() {
	const namespace = "default"
	ctx := context.Background()

	var (
		devices    *fakeDevices
		reconciler *HeatingScheduleReconciler
		now        time.Time
	)

	BeforeEach(func() {
		devices = newFakeDevices()
		now = time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
		reconciler = &HeatingScheduleReconciler{
			Client:         k8sClient,
			Scheme:         k8sClient.Scheme(),
			Devices:        devices,
			ResyncInterval: 6 * time.Hour,
			now:            func() time.Time { return now },
		}
	})

	create := func(name string, spec heatingv1alpha1.HeatingScheduleSpec) types.NamespacedName {
		hs := &heatingv1alpha1.HeatingSchedule{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
			Spec:       spec,
		}
		Expect(k8sClient.Create(ctx, hs)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, hs)).To(Succeed()) })
		return types.NamespacedName{Name: name, Namespace: namespace}
	}

	reconcileAndGet := func(key types.NamespacedName) (reconcile.Result, *heatingv1alpha1.HeatingSchedule) {
		res, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		hs := &heatingv1alpha1.HeatingSchedule{}
		Expect(k8sClient.Get(ctx, key, hs)).To(Succeed())
		return res, hs
	}

	It("publishes the weekly schedule and reports it in the status", func() {
		key := create("living-room", heatingv1alpha1.HeatingScheduleSpec{
			Devices:            []string{"living_room/heater"},
			DefaultTemperature: 17,
			Rules: []heatingv1alpha1.HeatingRule{
				{Days: []heatingv1alpha1.Weekday{"Mon", "Tue", "Wed", "Thu", "Fri"}, From: "06:30", To: "08:00", Temperature: 21},
			},
		})

		res, hs := reconcileAndGet(key)

		Expect(devices.published["living_room/heater"]).To(HaveLen(1))
		payload := devices.published["living_room/heater"][0]
		Expect(payload).To(HaveKeyWithValue("system_mode", "auto"))
		Expect(payload).To(HaveKeyWithValue("weekly_schedule_monday", "00:00/17 06:30/21 08:00/17"))
		Expect(payload).To(HaveKeyWithValue("weekly_schedule_sunday", "00:00/17"))

		Expect(hs.Status.ObservedGeneration).To(Equal(hs.Generation))
		Expect(hs.Status.Schedule).To(HaveKeyWithValue("monday", "00:00/17 06:30/21 08:00/17"))
		Expect(meta.IsStatusConditionTrue(hs.Status.Conditions, conditionReady)).To(BeTrue())
		Expect(res.RequeueAfter).To(Equal(6 * time.Hour))

		By("not publishing again while nothing changed")
		now = now.Add(time.Hour)
		reconcileAndGet(key)
		Expect(devices.published["living_room/heater"]).To(HaveLen(1))

		By("re-publishing once the resync interval has passed")
		now = now.Add(6 * time.Hour)
		reconcileAndGet(key)
		Expect(devices.published["living_room/heater"]).To(HaveLen(2))
	})

	It("re-publishes when a device reports a different schedule", func() {
		key := create("bedroom", heatingv1alpha1.HeatingScheduleSpec{
			Devices:            []string{"bedroom/heater"},
			DefaultTemperature: 18,
		})
		reconcileAndGet(key)
		Expect(devices.published["bedroom/heater"]).To(HaveLen(1))

		drifted := schedule.Week{}
		for _, d := range schedule.Days {
			drifted[d.Long] = "00:00/18"
		}
		drifted["monday"] = "00:00/25"
		devices.states["bedroom/heater"] = mqtt.DeviceState{Schedule: drifted, SystemMode: "auto", LastSeen: now}

		By("waiting out the minimum republish interval")
		now = now.Add(30 * time.Second)
		res, hs := reconcileAndGet(key)
		Expect(devices.published["bedroom/heater"]).To(HaveLen(1))
		Expect(hs.Status.Devices).To(ConsistOf(HaveField("InSync", false)))
		Expect(res.RequeueAfter).To(Equal(minRepublishInterval))

		now = now.Add(minRepublishInterval)
		reconcileAndGet(key)
		Expect(devices.published["bedroom/heater"]).To(HaveLen(2))
	})

	It("leaves devices alone while paused and re-applies the schedule afterwards", func() {
		key := create("kids-room", heatingv1alpha1.HeatingScheduleSpec{
			Devices:            []string{"kids_room/heater"},
			DefaultTemperature: 17,
		})
		reconcileAndGet(key)
		Expect(devices.published["kids_room/heater"]).To(HaveLen(1))

		By("a manual override pauses the schedule for 2 hours")
		hs := &heatingv1alpha1.HeatingSchedule{}
		Expect(k8sClient.Get(ctx, key, hs)).To(Succeed())
		pausedUntil := now.Add(2 * time.Hour)
		hs.Spec.PausedUntil = &metav1.Time{Time: pausedUntil}
		Expect(k8sClient.Update(ctx, hs)).To(Succeed())
		// The device now reports the manual "heat" mode, which would normally count as drift.
		manual := schedule.Week{}
		for _, d := range schedule.Days {
			manual[d.Long] = "00:00/17"
		}
		devices.states["kids_room/heater"] = mqtt.DeviceState{Schedule: manual, SystemMode: "heat", LastSeen: now}

		now = now.Add(10 * time.Minute)
		res, hs := reconcileAndGet(key)
		Expect(devices.published["kids_room/heater"]).To(HaveLen(1), "nothing may be written while paused")
		cond := meta.FindStatusCondition(hs.Status.Conditions, conditionReady)
		Expect(cond.Reason).To(Equal("Paused"))
		Expect(res.RequeueAfter).To(Equal(pausedUntil.Sub(now) + time.Second))

		By("re-applying schedule and auto mode once the pause has ended")
		now = pausedUntil.Add(time.Second)
		_, hs = reconcileAndGet(key)
		Expect(devices.published["kids_room/heater"]).To(HaveLen(2))
		Expect(devices.published["kids_room/heater"][1]).To(HaveKeyWithValue("system_mode", "auto"))
		Expect(meta.IsStatusConditionTrue(hs.Status.Conditions, conditionReady)).To(BeTrue())
		Expect(hs.Spec.PausedUntil).To(BeNil(), "the expired pause is removed")
		Expect(hs.Status.ObservedGeneration).To(Equal(hs.Generation), "removing it is no spec change to apply")

		By("not re-applying again on the next reconcile")
		devices.states["kids_room/heater"] = mqtt.DeviceState{Schedule: manual, SystemMode: "auto", LastSeen: now}
		now = now.Add(time.Minute)
		reconcileAndGet(key)
		Expect(devices.published["kids_room/heater"]).To(HaveLen(2))
	})

	It("keeps a setpoint set by hand until the next schedule change", func() {
		reconciler.ResyncInterval = time.Hour
		// now is Saturday 13:00 in Berlin; the schedule changes next at 18:00 Berlin = 17:00 UTC.
		key := create("hall", heatingv1alpha1.HeatingScheduleSpec{
			Devices:            []string{"hall/heater"},
			DefaultTemperature: 17,
			Rules: []heatingv1alpha1.HeatingRule{
				{Days: []heatingv1alpha1.Weekday{"Sat"}, From: "18:00", To: "22:00", Temperature: 21},
			},
		})
		_, hs := reconcileAndGet(key)
		Expect(devices.published["hall/heater"]).To(HaveLen(1))
		change := time.Date(2026, 11, 14, 17, 0, 0, 0, time.UTC)

		By("tolerating the heat mode a manual setpoint switches the TRV to")
		devices.states["hall/heater"] = mqtt.DeviceState{Schedule: hs.Status.Schedule, SystemMode: "heat", LastSeen: now}
		now = now.Add(5 * time.Minute)
		res, hs := reconcileAndGet(key)
		Expect(devices.published["hall/heater"]).To(HaveLen(1))
		Expect(hs.Status.Devices).To(ConsistOf(HaveField("InSync", true)))
		Expect(res.RequeueAfter).To(Equal(55 * time.Minute)) // resync comes before the change

		By("a resync rewriting the schedule but not the mode")
		now = now.Add(time.Hour)
		res, _ = reconcileAndGet(key)
		Expect(devices.published["hall/heater"]).To(HaveLen(2))
		Expect(devices.published["hall/heater"][1]).NotTo(HaveKey("system_mode"))
		Expect(devices.published["hall/heater"][1]).To(HaveKey("weekly_schedule_saturday"))

		By("restoring auto mode at the next schedule change")
		now = change.Add(time.Second)
		reconcileAndGet(key)
		Expect(devices.published["hall/heater"]).To(HaveLen(3))
		Expect(devices.published["hall/heater"][2]).To(HaveKeyWithValue("system_mode", "auto"))

		By("starting a new override after the device was back in auto")
		devices.states["hall/heater"] = mqtt.DeviceState{Schedule: hs.Status.Schedule, SystemMode: "auto", LastSeen: now}
		now = now.Add(time.Minute)
		reconcileAndGet(key)
		devices.states["hall/heater"] = mqtt.DeviceState{Schedule: hs.Status.Schedule, SystemMode: "heat", LastSeen: now}
		now = now.Add(5 * time.Minute)
		reconcileAndGet(key)
		Expect(devices.published["hall/heater"]).To(HaveLen(3))
	})

	It("still corrects a TRV switched off by hand", func() {
		key := create("attic", heatingv1alpha1.HeatingScheduleSpec{
			Devices:            []string{"attic/heater"},
			DefaultTemperature: 17,
		})
		_, hs := reconcileAndGet(key)
		devices.states["attic/heater"] = mqtt.DeviceState{Schedule: hs.Status.Schedule, SystemMode: "off", LastSeen: now}
		now = now.Add(minRepublishInterval)
		reconcileAndGet(key)
		Expect(devices.published["attic/heater"]).To(HaveLen(2))
		Expect(devices.published["attic/heater"][1]).To(HaveKeyWithValue("system_mode", "auto"))
	})

	It("removes a pausedUntil that has already expired", func() {
		past := metav1.NewTime(now.Add(-24 * time.Hour))
		key := create("stale-pause", heatingv1alpha1.HeatingScheduleSpec{
			Devices:            []string{"stale/heater"},
			DefaultTemperature: 17,
			PausedUntil:        &past,
		})
		_, hs := reconcileAndGet(key)
		Expect(hs.Spec.PausedUntil).To(BeNil())
		Expect(devices.published["stale/heater"]).To(HaveLen(1))

		now = now.Add(time.Minute)
		reconcileAndGet(key)
		Expect(devices.published["stale/heater"]).To(HaveLen(1), "no republish caused by the cleanup")
	})

	It("reports an invalid schedule without publishing", func() {
		key := create("office", heatingv1alpha1.HeatingScheduleSpec{
			Devices:            []string{"office/heater"},
			DefaultTemperature: 17,
			Rules: []heatingv1alpha1.HeatingRule{
				{Days: []heatingv1alpha1.Weekday{"Mon"}, From: "06:00", To: "09:00", Temperature: 21},
				{Days: []heatingv1alpha1.Weekday{"Mon"}, From: "08:00", To: "10:00", Temperature: 20},
			},
		})

		_, hs := reconcileAndGet(key)

		Expect(devices.published).To(BeEmpty())
		cond := meta.FindStatusCondition(hs.Status.Conditions, conditionReady)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal("InvalidSchedule"))
	})
})
