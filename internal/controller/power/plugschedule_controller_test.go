package power

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	powerv1alpha1 "github.com/danielklt/mqtt-schedule-operator/api/power/v1alpha1"
	"github.com/danielklt/mqtt-schedule-operator/internal/mqtt"
)

// fakeDevices records published payloads and returns canned device states.
type fakeDevices struct {
	published map[string][]map[string]any
	states    map[string]mqtt.DeviceState
}

func (f *fakeDevices) SetDevice(device string, payload map[string]any) error {
	f.published[device] = append(f.published[device], payload)
	return nil
}

func (f *fakeDevices) State(device string) (mqtt.DeviceState, bool) {
	s, ok := f.states[device]
	return s, ok
}

var _ = Describe("PlugSchedule Controller", func() {
	const (
		namespace = "default"
		plug      = "office_room/plug/daniel"
	)
	ctx := context.Background()
	berlin, _ := time.LoadLocation("Europe/Berlin")

	var (
		devices    *fakeDevices
		reconciler *PlugScheduleReconciler
		now        time.Time
	)

	BeforeEach(func() {
		devices = &fakeDevices{published: map[string][]map[string]any{}, states: map[string]mqtt.DeviceState{}}
		now = time.Date(2026, 11, 16, 7, 30, 0, 0, berlin) // Monday 07:30
		reconciler = &PlugScheduleReconciler{
			Client: k8sClient, Scheme: k8sClient.Scheme(), Devices: devices,
			now: func() time.Time { return now },
		}
	})

	// Mon–Fri 08:00–18:00 on.
	workdays := powerv1alpha1.PlugScheduleSpec{
		Devices: []string{plug},
		Rules: []powerv1alpha1.PlugRule{
			{Days: []powerv1alpha1.Weekday{"Mon", "Tue", "Wed", "Thu", "Fri"}, From: "08:00", To: "18:00"},
		},
	}

	create := func(name string, spec powerv1alpha1.PlugScheduleSpec) types.NamespacedName {
		ps := &powerv1alpha1.PlugSchedule{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}, Spec: spec}
		Expect(k8sClient.Create(ctx, ps)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, ps)).To(Succeed()) })
		return types.NamespacedName{Name: name, Namespace: namespace}
	}

	reconcileAndGet := func(key types.NamespacedName) (reconcile.Result, *powerv1alpha1.PlugSchedule) {
		res, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		ps := &powerv1alpha1.PlugSchedule{}
		Expect(k8sClient.Get(ctx, key, ps)).To(Succeed())
		return res, ps
	}

	states := func() []any {
		out := make([]any, 0, len(devices.published[plug]))
		for _, p := range devices.published[plug] {
			out = append(out, p["state"])
		}
		return out
	}

	It("applies defaults, switches at the rule times and reports the next switch", func() {
		key := create("daniel", workdays)

		res, ps := reconcileAndGet(key)
		Expect(ps.Spec.DefaultState).To(Equal(powerv1alpha1.StateOff), "CRD default")
		Expect(ps.Spec.Rules[0].State).To(Equal(powerv1alpha1.StateOn), "CRD default")
		Expect(ps.Spec.TimeZone).To(Equal("Europe/Berlin"), "CRD default")
		Expect(states()).To(Equal([]any{"OFF"}), "a new schedule sets the current state once")
		Expect(ps.Status.DesiredState).To(Equal(powerv1alpha1.StateOff))
		Expect(ps.Status.NextState).To(Equal(powerv1alpha1.StateOn))
		Expect(ps.Status.NextTransitionTime.Time).To(BeTemporally("==", time.Date(2026, 11, 16, 8, 0, 0, 0, berlin)))
		Expect(meta.IsStatusConditionTrue(ps.Status.Conditions, conditionReady)).To(BeTrue())
		Expect(res.RequeueAfter).To(Equal(30*time.Minute+time.Second), "wake up right after 08:00")

		By("leaving a manually switched plug alone between switching times")
		devices.states[plug] = mqtt.DeviceState{State: "ON", LastSeen: now}
		now = now.Add(15 * time.Minute)
		_, ps = reconcileAndGet(key)
		Expect(states()).To(HaveLen(1))
		Expect(ps.Status.Devices).To(ConsistOf(HaveField("InSync", false)))

		By("switching on at 08:00")
		now = time.Date(2026, 11, 16, 8, 0, 1, 0, berlin)
		res, ps = reconcileAndGet(key)
		Expect(states()).To(Equal([]any{"OFF", "ON"}))
		Expect(ps.Status.NextTransitionTime.Time).To(BeTemporally("==", time.Date(2026, 11, 16, 18, 0, 0, 0, berlin)))
		Expect(res.RequeueAfter).To(Equal(time.Hour), "capped at maxRequeue")

		By("not switching again until 18:00")
		now = now.Add(5 * time.Hour)
		reconcileAndGet(key)
		Expect(states()).To(HaveLen(2))

		By("switching off at 18:00")
		now = time.Date(2026, 11, 16, 18, 0, 1, 0, berlin)
		reconcileAndGet(key)
		Expect(states()).To(Equal([]any{"OFF", "ON", "OFF"}))
	})

	It("holds a manual override until pausedUntil and then applies the schedule", func() {
		key := create("paused", workdays)
		reconcileAndGet(key) // OFF at 07:30

		By("pausing until the next switching time (chat: 'plug daniel an')")
		ps := &powerv1alpha1.PlugSchedule{}
		Expect(k8sClient.Get(ctx, key, ps)).To(Succeed())
		until := metav1.NewTime(time.Date(2026, 11, 16, 18, 0, 0, 0, berlin))
		ps.Spec.PausedUntil = &until
		Expect(k8sClient.Update(ctx, ps)).To(Succeed())

		now = time.Date(2026, 11, 16, 8, 0, 1, 0, berlin) // the 08:00 switch falls into the pause
		res, ps := reconcileAndGet(key)
		Expect(states()).To(Equal([]any{"OFF"}), "nothing published while paused")
		Expect(meta.FindStatusCondition(ps.Status.Conditions, conditionReady).Reason).To(Equal("Paused"))
		Expect(res.RequeueAfter).To(Equal(time.Hour), "capped at maxRequeue")

		By("applying the schedule's state once the pause ends")
		now = time.Date(2026, 11, 16, 18, 0, 1, 0, berlin)
		_, ps = reconcileAndGet(key)
		Expect(states()).To(Equal([]any{"OFF", "OFF"}))
		Expect(ps.Spec.PausedUntil).To(BeNil(), "the expired pause is removed")
		Expect(ps.Status.ObservedGeneration).To(Equal(ps.Generation))
		now = now.Add(time.Minute)
		reconcileAndGet(key)
		Expect(states()).To(HaveLen(2), "only once")
	})

	It("never switches on with offOnly", func() {
		// On by default, off 00:00–06:00 (TV: off at midnight, on only by hand).
		key := create("offonly", powerv1alpha1.PlugScheduleSpec{
			Devices: []string{plug}, DefaultState: powerv1alpha1.StateOn, OffOnly: true,
			Rules: []powerv1alpha1.PlugRule{{Days: []powerv1alpha1.Weekday{"Mon", "Tue", "Wed", "Thu", "Fri", "Sat", "Sun"},
				From: "00:00", To: "06:00", State: powerv1alpha1.StateOff}},
		})

		_, ps := reconcileAndGet(key)
		Expect(states()).To(BeEmpty(), "a new schedule does not switch on")
		Expect(ps.Status.NextState).To(Equal(powerv1alpha1.StateOff))
		Expect(ps.Status.NextTransitionTime.Time).To(BeTemporally("==", time.Date(2026, 11, 17, 0, 0, 0, 0, berlin)))

		now = time.Date(2026, 11, 17, 0, 0, 1, 0, berlin)
		_, ps = reconcileAndGet(key)
		Expect(states()).To(Equal([]any{"OFF"}))
		Expect(ps.Status.NextTransitionTime.Time).To(BeTemporally("==", time.Date(2026, 11, 18, 0, 0, 0, 0, berlin)),
			"the 06:00 switch-on is skipped")

		now = time.Date(2026, 11, 17, 6, 0, 1, 0, berlin)
		reconcileAndGet(key)
		Expect(states()).To(Equal([]any{"OFF"}), "not switched on at 06:00")
	})

	It("does nothing while suspended and reports invalid schedules", func() {
		spec := workdays.DeepCopy()
		spec.Suspend = true
		_, ps := reconcileAndGet(create("suspended", *spec))
		Expect(states()).To(BeEmpty())
		Expect(meta.FindStatusCondition(ps.Status.Conditions, conditionReady).Reason).To(Equal("Suspended"))
		Expect(ps.Status.DesiredState).To(Equal(powerv1alpha1.StateOff), "status still shows the plan")

		invalid := workdays.DeepCopy()
		invalid.Rules = append(invalid.Rules, powerv1alpha1.PlugRule{Days: []powerv1alpha1.Weekday{"Mon"}, From: "17:00", To: "19:00"})
		_, ps = reconcileAndGet(create("overlap", *invalid))
		Expect(states()).To(BeEmpty())
		Expect(meta.FindStatusCondition(ps.Status.Conditions, conditionReady).Reason).To(Equal("InvalidSchedule"))
	})

	It("rejects an invalid state in the CRD", func() {
		ps := &powerv1alpha1.PlugSchedule{
			ObjectMeta: metav1.ObjectMeta{Name: "bad-state", Namespace: namespace},
			Spec:       powerv1alpha1.PlugScheduleSpec{Devices: []string{plug}, DefaultState: "on"},
		}
		Expect(k8sClient.Create(ctx, ps)).NotTo(Succeed())
	})
})
