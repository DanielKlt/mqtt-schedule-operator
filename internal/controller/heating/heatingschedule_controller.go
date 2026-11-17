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
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	heatingv1alpha1 "github.com/danielklt/mqtt-schedule-operator/api/heating/v1alpha1"
	"github.com/danielklt/mqtt-schedule-operator/internal/mqtt"
	"github.com/danielklt/mqtt-schedule-operator/internal/schedule"
)

const (
	conditionReady = "Ready"
	devicesIndex   = ".spec.devices"

	// minRepublishInterval keeps a device that reports a stale schedule (e.g. while it
	// is still applying the last write) from being flooded with writes.
	minRepublishInterval = 2 * time.Minute
)

// Devices is the zigbee2mqtt side of the reconciler; *mqtt.Client implements it.
type Devices interface {
	SetDevice(device string, payload map[string]any) error
	State(device string) (mqtt.DeviceState, bool)
}

// HeatingScheduleReconciler reconciles a HeatingSchedule object
type HeatingScheduleReconciler struct {
	client.Client
	Scheme  *runtime.Scheme
	Devices Devices

	// ResyncInterval re-publishes the schedule even when nothing changed, which also
	// covers devices that never reported their state.
	ResyncInterval time.Duration

	// DeviceEvents receives one event per device state update (object name = device).
	DeviceEvents <-chan event.GenericEvent

	// now is overridable in tests.
	now func() time.Time
}

// +kubebuilder:rbac:groups=heating.home,resources=heatingschedules,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups=heating.home,resources=heatingschedules/status,verbs=get;update;patch

// Reconcile writes the desired weekly schedule into every TRV listed in the HeatingSchedule.
func (r *HeatingScheduleReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	var hs heatingv1alpha1.HeatingSchedule
	if err := r.Get(ctx, req.NamespacedName, &hs); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	orig := hs.DeepCopy()
	now := r.clock()

	if hs.Spec.Suspend {
		setReady(&hs, metav1.ConditionFalse, "Suspended", "spec.suspend is true; devices are left unchanged")
		return ctrl.Result{}, r.patchStatus(ctx, orig, &hs)
	}

	desired, err := schedule.Build(hs.Spec)
	if err != nil {
		hs.Status.Schedule = nil
		setReady(&hs, metav1.ConditionFalse, "InvalidSchedule", err.Error())
		// A spec change triggers the next reconcile; retrying would not help.
		return ctrl.Result{}, r.patchStatus(ctx, orig, &hs)
	}
	hs.Status.Schedule = desired

	mode := hs.Spec.Mode
	if mode == "" {
		mode = heatingv1alpha1.ModeAuto
	}

	devices, drifted := r.observe(hs.Spec.Devices, desired, mode)
	hs.Status.Devices = devices

	lastApplied := time.Time{}
	if hs.Status.LastAppliedTime != nil {
		lastApplied = hs.Status.LastAppliedTime.Time
	}

	// A manual override (spec.pausedUntil) keeps the operator's hands off the devices,
	// including drift correction, until it expires.
	if p := hs.Spec.PausedUntil; p != nil && now.Before(p.Time) {
		setReady(&hs, metav1.ConditionFalse, "Paused",
			fmt.Sprintf("manual override until %s; devices are left unchanged", p.Format(time.RFC3339)))
		if err := r.patchStatus(ctx, orig, &hs); err != nil {
			return ctrl.Result{}, err
		}
		// Wake up right after the pause to re-apply the schedule.
		return ctrl.Result{RequeueAfter: p.Sub(now) + time.Second}, nil
	}

	specChanged := hs.Status.ObservedGeneration != hs.Generation
	resyncDue := now.Sub(lastApplied) >= r.ResyncInterval
	driftRepublish := drifted && now.Sub(lastApplied) >= minRepublishInterval
	// The pause has ended but the schedule wasn't written since it started.
	pauseEnded := hs.Spec.PausedUntil != nil && lastApplied.Before(hs.Spec.PausedUntil.Time)

	if specChanged || resyncDue || driftRepublish || pauseEnded {
		payload := map[string]any{"system_mode": string(mode)}
		for day, s := range desired {
			payload["weekly_schedule_"+day] = s
		}
		for _, d := range hs.Spec.Devices {
			if err := r.Devices.SetDevice(d, payload); err != nil {
				setReady(&hs, metav1.ConditionFalse, "PublishFailed", fmt.Sprintf("device %s: %v", d, err))
				if perr := r.patchStatus(ctx, orig, &hs); perr != nil {
					log.Error(perr, "failed to update status")
				}
				return ctrl.Result{}, err
			}
		}
		log.Info("published schedule", "devices", hs.Spec.Devices, "specChanged", specChanged, "resync", resyncDue,
			"drift", driftRepublish, "pauseEnded", pauseEnded)
		hs.Status.ObservedGeneration = hs.Generation
		hs.Status.LastAppliedTime = &metav1.Time{Time: now}
		lastApplied = now
	}

	// The pause is over and the schedule is applied again: drop the expired pausedUntil, so
	// "kubectl get hs" only shows active pauses.
	if hs.Spec.PausedUntil != nil && hs.Status.ObservedGeneration == hs.Generation {
		if err := r.clearPause(ctx, &hs); err != nil {
			return ctrl.Result{}, err
		}
		// Clearing bumped the generation; nothing else changed, so don't republish for it.
		hs.Status.ObservedGeneration = hs.Generation
	}

	setReady(&hs, metav1.ConditionTrue, "Applied", fmt.Sprintf("schedule published to %d device(s)", len(hs.Spec.Devices)))
	if err := r.patchStatus(ctx, orig, &hs); err != nil {
		return ctrl.Result{}, err
	}

	// Come back for the next resync, or sooner to retry a device that is still out of sync.
	next := r.ResyncInterval - now.Sub(lastApplied)
	if drifted && next > minRepublishInterval {
		next = minRepublishInterval
	}
	return ctrl.Result{RequeueAfter: next}, nil
}

// observe compares each device's reported state with the desired one. drifted is true
// when a device that has reported its state differs from the desired schedule or mode.
func (r *HeatingScheduleReconciler) observe(names []string, desired schedule.Week, mode heatingv1alpha1.HeatingMode) ([]heatingv1alpha1.DeviceStatus, bool) {
	out := make([]heatingv1alpha1.DeviceStatus, 0, len(names))
	drifted := false
	for _, name := range names {
		ds := heatingv1alpha1.DeviceStatus{Name: name}
		if s, ok := r.Devices.State(name); ok {
			ds.LastSeen = &metav1.Time{Time: s.LastSeen}
			ds.InSync = schedule.WeekEqual(desired, s.Schedule) && (s.SystemMode == "" || s.SystemMode == string(mode))
			drifted = drifted || !ds.InSync
		}
		out = append(out, ds)
	}
	return out, drifted
}

// clearPause removes spec.pausedUntil. The optimistic lock makes it fail (and the reconcile
// retry) if the chat service set a new pause in the meantime.
func (r *HeatingScheduleReconciler) clearPause(ctx context.Context, hs *heatingv1alpha1.HeatingSchedule) error {
	before := hs.DeepCopy()
	hs.Spec.PausedUntil = nil
	// Patch overwrites the object with the server's copy, whose status is still the old one;
	// keep the status computed in this reconcile.
	status := hs.Status.DeepCopy()
	if err := r.Patch(ctx, hs, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
		return err
	}
	hs.Status = *status
	return nil
}

func (r *HeatingScheduleReconciler) patchStatus(ctx context.Context, orig, hs *heatingv1alpha1.HeatingSchedule) error {
	return r.Status().Patch(ctx, hs, client.MergeFrom(orig))
}

func (r *HeatingScheduleReconciler) clock() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}

func setReady(hs *heatingv1alpha1.HeatingSchedule, status metav1.ConditionStatus, reason, msg string) {
	meta.SetStatusCondition(&hs.Status.Conditions, metav1.Condition{
		Type:               conditionReady,
		Status:             status,
		Reason:             reason,
		Message:            msg,
		ObservedGeneration: hs.Generation,
	})
}

// schedulesForDevice maps a device state update to every HeatingSchedule listing that device.
func (r *HeatingScheduleReconciler) schedulesForDevice(ctx context.Context, obj client.Object) []reconcile.Request {
	var list heatingv1alpha1.HeatingScheduleList
	if err := r.List(ctx, &list, client.MatchingFields{devicesIndex: obj.GetName()}); err != nil {
		logf.FromContext(ctx).Error(err, "failed to list schedules for device", "device", obj.GetName())
		return nil
	}
	reqs := make([]reconcile.Request, 0, len(list.Items))
	for _, hs := range list.Items {
		reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: hs.Namespace, Name: hs.Name}})
	}
	return reqs
}

// SetupWithManager sets up the controller with the Manager.
func (r *HeatingScheduleReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.ResyncInterval <= 0 {
		r.ResyncInterval = 6 * time.Hour
	}
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &heatingv1alpha1.HeatingSchedule{}, devicesIndex,
		func(o client.Object) []string { return o.(*heatingv1alpha1.HeatingSchedule).Spec.Devices },
	); err != nil {
		return err
	}

	b := ctrl.NewControllerManagedBy(mgr).
		For(&heatingv1alpha1.HeatingSchedule{}).
		Named("heatingschedule")
	if r.DeviceEvents != nil {
		b = b.WatchesRawSource(source.Channel(r.DeviceEvents, handler.EnqueueRequestsFromMapFunc(r.schedulesForDevice)))
	}
	return b.Complete(r)
}

// DeviceEvent builds the event the MQTT client sends for a device state update.
func DeviceEvent(device string) event.GenericEvent {
	return event.GenericEvent{Object: &metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{Name: device}}}
}
