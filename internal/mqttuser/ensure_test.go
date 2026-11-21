package mqttuser

import (
	"context"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func objects() (*corev1.Secret, *appsv1.Deployment) {
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "mosquitto-users", Namespace: "home-system"},
		Data:       map[string][]byte{"zigbee2mqtt": []byte("existing")},
	}
	deploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "mosquitto", Namespace: "home-system"},
	}
	return secret, deploy
}

var opts = Options{Namespace: "home-system", Secret: "mosquitto-users", Deployment: "mosquitto", User: "schedule-operator"}

func TestEnsureAddsMissingUserAndRestartsMosquitto(t *testing.T) {
	secret, deploy := objects()
	cs := fake.NewClientset(secret, deploy)
	now := time.Date(2026, 11, 15, 10, 0, 0, 0, time.UTC)

	created, err := Ensure(context.Background(), cs, opts, now)
	if err != nil || !created {
		t.Fatalf("want created, got created=%v err=%v", created, err)
	}

	got, _ := cs.CoreV1().Secrets("home-system").Get(context.Background(), "mosquitto-users", metav1.GetOptions{})
	if len(got.Data["schedule-operator"]) != 43 {
		t.Errorf("want a 43-char password, got %d chars", len(got.Data["schedule-operator"]))
	}
	if string(got.Data["zigbee2mqtt"]) != "existing" {
		t.Error("existing users must be kept")
	}

	d, _ := cs.AppsV1().Deployments("home-system").Get(context.Background(), "mosquitto", metav1.GetOptions{})
	if d.Spec.Template.Annotations[RestartAnnotation] != "2026-11-15T10:00:00Z" {
		t.Errorf("mosquitto not restarted, annotations: %v", d.Spec.Template.Annotations)
	}
}

func TestEnsureLeavesExistingUserAlone(t *testing.T) {
	secret, deploy := objects()
	secret.Data["schedule-operator"] = []byte("keep-me")
	cs := fake.NewClientset(secret, deploy)

	created, err := Ensure(context.Background(), cs, opts, time.Now())
	if err != nil || created {
		t.Fatalf("want no change, got created=%v err=%v", created, err)
	}
	got, _ := cs.CoreV1().Secrets("home-system").Get(context.Background(), "mosquitto-users", metav1.GetOptions{})
	if string(got.Data["schedule-operator"]) != "keep-me" {
		t.Error("existing password must not be rotated")
	}
	d, _ := cs.AppsV1().Deployments("home-system").Get(context.Background(), "mosquitto", metav1.GetOptions{})
	if _, ok := d.Spec.Template.Annotations[RestartAnnotation]; ok {
		t.Error("mosquitto must not restart when nothing changed")
	}
}

func TestEnsureFailsWithoutSecret(t *testing.T) {
	_, deploy := objects()
	if _, err := Ensure(context.Background(), fake.NewClientset(deploy), opts, time.Now()); err == nil {
		t.Fatal("want error when the users secret is missing")
	}
}
