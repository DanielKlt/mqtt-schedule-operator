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

package power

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

	powerv1alpha1 "github.com/danielklt/mqtt-schedule-operator/api/power/v1alpha1"
	"github.com/danielklt/mqtt-schedule-operator/internal/mqtt"
	"github.com/danielklt/mqtt-schedule-operator/internal/plugschedule"
)

const (
	conditionReady = "Ready"
	devicesIndex   = ".spec.devices"

	// maxRequeue bounds how long a schedule waits without a look, so status (and a missed
	// wake-up after e.g. a clock jump) never lags by more than this.
	maxRequeue = time.Hour
)

// Devices is the zigbee2mqtt side of the reconciler; *mqtt.Client implements it.
type Devices interface {
	SetDevice(device string, payload map[string]any) error
	State(device string) (mqtt.DeviceState, bool)
}

// PlugScheduleReconciler switches plugs on and off according to a PlugSchedule.
//
// It publishes {"state": ...} only on edges: after a spec change, when a switching time is
// reached, and when a pause (spec.pausedUntil) ends. In between it leaves the plugs alone, so a
// manual switch (button, zigbee2mqtt UI) holds until the next switching time.
type PlugScheduleReconciler struct {
	client.Client
	Scheme  *runtime.Scheme
	Devices Devices

	// DeviceEvents receives one event per device state update (object name = device).
	DeviceEvents <-chan event.GenericEvent

	now func() time.Time // overridable in tests
}

// +kubebuilder:rbac:groups=power.home,resources=plugschedules,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups=power.home,resources=plugschedules/status,verbs=get;update;patch

// Reconcile applies the state the schedule wants to every plug listed in the PlugSchedule.
func (r *PlugScheduleReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	var ps powerv1alpha1.PlugSchedule
	if err := r.Get(ctx, req.NamespacedName, &ps); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	orig := ps.DeepCopy()
	now := r.clock()

	sched, err := plugschedule.New(ps.Spec)
	if err != nil {
		ps.Status.DesiredState, ps.Status.NextState, ps.Status.NextTransitionTime = "", "", nil
		setReady(&ps, metav1.ConditionFalse, "InvalidSchedule", err.Error())
		return ctrl.Result{}, r.patchStatus(ctx, orig, &ps)
	}
	ev := sched.Evaluate(now)
	ps.Status.DesiredState = ev.State
	// The next switch the operator really makes; chat-service pauses until it.
	next := ev
	if ps.Spec.OffOnly && next.NextState == powerv1alpha1.StateOn {
		next = sched.Evaluate(next.NextTransition)
	}
	ps.Status.NextState, ps.Status.NextTransitionTime = "", nil
	if !next.NextTransition.IsZero() {
		ps.Status.NextState = next.NextState
		ps.Status.NextTransitionTime = &metav1.Time{Time: next.NextTransition}
	}
	ps.Status.Devices = r.observe(ps.Spec.Devices, ev.State)

	if ps.Spec.Suspend {
		setReady(&ps, metav1.ConditionFalse, "Suspended", "spec.suspend is true; plugs are left unchanged")
		return r.requeue(ev, now, nil), r.patchStatus(ctx, orig, &ps)
	}

	if p := ps.Spec.PausedUntil; p != nil && now.Before(p.Time) {
		setReady(&ps, metav1.ConditionFalse, "Paused",
			fmt.Sprintf("manual override until %s; plugs are left unchanged", p.Format(time.RFC3339)))
		if err := r.patchStatus(ctx, orig, &ps); err != nil {
			return ctrl.Result{}, err
		}
		return r.requeue(ev, now, &p.Time), nil
	}

	lastApplied := time.Time{}
	if ps.Status.LastAppliedTime != nil {
		lastApplied = ps.Status.LastAppliedTime.Time
	}
	specChanged := ps.Status.ObservedGeneration != ps.Generation
	transitionDue := !ev.LastTransition.IsZero() && lastApplied.Before(ev.LastTransition)
	pauseEnded := ps.Spec.PausedUntil != nil && lastApplied.Before(ps.Spec.PausedUntil.Time)

	if specChanged || transitionDue || pauseEnded {
		payload := map[string]any{"state": string(ev.State)}
		devices := ps.Spec.Devices
		if ps.Spec.OffOnly && ev.State == powerv1alpha1.StateOn {
			devices = nil
		}
		for _, d := range devices {
			if err := r.Devices.SetDevice(d, payload); err != nil {
				setReady(&ps, metav1.ConditionFalse, "PublishFailed", fmt.Sprintf("device %s: %v", d, err))
				if perr := r.patchStatus(ctx, orig, &ps); perr != nil {
					log.Error(perr, "failed to update status")
				}
				return ctrl.Result{}, err
			}
		}
		log.Info("switched plugs", "devices", devices, "state", ev.State,
			"specChanged", specChanged, "transition", transitionDue, "pauseEnded", pauseEnded)
		ps.Status.ObservedGeneration = ps.Generation
		ps.Status.LastAppliedTime = &metav1.Time{Time: now}
	}

	// The pause is over and the plan's state is applied: drop the expired pausedUntil, so
	// "kubectl get ps" only shows active pauses.
	if ps.Spec.PausedUntil != nil && ps.Status.ObservedGeneration == ps.Generation {
		if err := r.clearPause(ctx, &ps); err != nil {
			return ctrl.Result{}, err
		}
		// Clearing bumped the generation; nothing else changed, so don't switch again for it.
		ps.Status.ObservedGeneration = ps.Generation
	}

	msg := fmt.Sprintf("%d plug(s) %s", len(ps.Spec.Devices), ev.State)
	if !next.NextTransition.IsZero() {
		msg += fmt.Sprintf(", %s at %s", next.NextState, next.NextTransition.Format(time.RFC3339))
	}
	setReady(&ps, metav1.ConditionTrue, "Applied", msg)
	if err := r.patchStatus(ctx, orig, &ps); err != nil {
		return ctrl.Result{}, err
	}
	return r.requeue(ev, now, nil), nil
}

// requeue wakes up right after the next switching time or the end of a pause, at most maxRequeue later.
func (r *PlugScheduleReconciler) requeue(ev plugschedule.Evaluation, now time.Time, pausedUntil *time.Time) ctrl.Result {
	next := maxRequeue
	for _, t := range []*time.Time{&ev.NextTransition, pausedUntil} {
		if t != nil && !t.IsZero() {
			if d := t.Sub(now) + time.Second; d > 0 && d < next {
				next = d
			}
		}
	}
	return ctrl.Result{RequeueAfter: next}
}

func (r *PlugScheduleReconciler) observe(names []string, desired powerv1alpha1.PlugState) []powerv1alpha1.PlugDeviceStatus {
	out := make([]powerv1alpha1.PlugDeviceStatus, 0, len(names))
	for _, name := range names {
		ds := powerv1alpha1.PlugDeviceStatus{Name: name}
		if s, ok := r.Devices.State(name); ok && s.State != "" {
			ds.State = powerv1alpha1.PlugState(s.State)
			ds.InSync = ds.State == desired
			ds.LastSeen = &metav1.Time{Time: s.LastSeen}
		}
		out = append(out, ds)
	}
	return out
}

// clearPause removes spec.pausedUntil. The optimistic lock makes it fail (and the reconcile
// retry) if the chat service set a new pause in the meantime.
func (r *PlugScheduleReconciler) clearPause(ctx context.Context, ps *powerv1alpha1.PlugSchedule) error {
	before := ps.DeepCopy()
	ps.Spec.PausedUntil = nil
	// Patch overwrites the object with the server's copy, whose status is still the old one;
	// keep the status computed in this reconcile.
	status := ps.Status.DeepCopy()
	if err := r.Patch(ctx, ps, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
		return err
	}
	ps.Status = *status
	return nil
}

func (r *PlugScheduleReconciler) patchStatus(ctx context.Context, orig, ps *powerv1alpha1.PlugSchedule) error {
	return r.Status().Patch(ctx, ps, client.MergeFrom(orig))
}

func (r *PlugScheduleReconciler) clock() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}

func setReady(ps *powerv1alpha1.PlugSchedule, status metav1.ConditionStatus, reason, msg string) {
	meta.SetStatusCondition(&ps.Status.Conditions, metav1.Condition{
		Type: conditionReady, Status: status, Reason: reason, Message: msg, ObservedGeneration: ps.Generation,
	})
}

// schedulesForDevice maps a device state update to every PlugSchedule listing that device.
func (r *PlugScheduleReconciler) schedulesForDevice(ctx context.Context, obj client.Object) []reconcile.Request {
	var list powerv1alpha1.PlugScheduleList
	if err := r.List(ctx, &list, client.MatchingFields{devicesIndex: obj.GetName()}); err != nil {
		logf.FromContext(ctx).Error(err, "failed to list plug schedules for device", "device", obj.GetName())
		return nil
	}
	reqs := make([]reconcile.Request, 0, len(list.Items))
	for _, ps := range list.Items {
		reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ps.Namespace, Name: ps.Name}})
	}
	return reqs
}

// SetupWithManager sets up the controller with the Manager.
func (r *PlugScheduleReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &powerv1alpha1.PlugSchedule{}, devicesIndex,
		func(o client.Object) []string { return o.(*powerv1alpha1.PlugSchedule).Spec.Devices },
	); err != nil {
		return err
	}
	b := ctrl.NewControllerManagedBy(mgr).
		For(&powerv1alpha1.PlugSchedule{}).
		Named("power-plugschedule")
	if r.DeviceEvents != nil {
		b = b.WatchesRawSource(source.Channel(r.DeviceEvents, handler.EnqueueRequestsFromMapFunc(r.schedulesForDevice)))
	}
	return b.Complete(r)
}
