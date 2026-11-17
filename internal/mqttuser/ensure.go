// Package mqttuser makes sure an MQTT user exists in the Mosquitto users Secret.
//
// Mosquitto in home-system builds its password file from a Secret (key = username,
// value = password) in an init container. Adding a user therefore means adding a key
// and restarting Mosquitto so the password file is rebuilt.
package mqttuser

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
)

// RestartAnnotation is set on the Mosquitto pod template to roll it after a user was added.
const RestartAnnotation = "heating.home/mqtt-users-changed-at"

// Options selects the user and the Mosquitto objects to update.
type Options struct {
	Namespace  string // namespace of the Secret and the Deployment
	Secret     string // users Secret, e.g. "mosquitto-users"
	Deployment string // Mosquitto Deployment to restart, e.g. "mosquitto"; empty = no restart
	User       string // username to ensure, e.g. "schedule-operator"
}

// Ensure adds Options.User with a random password to the users Secret if it is missing,
// then restarts the Mosquitto Deployment. It returns false if the user already existed,
// in which case nothing is changed.
func Ensure(ctx context.Context, cs kubernetes.Interface, o Options, now time.Time) (bool, error) {
	secret, err := cs.CoreV1().Secrets(o.Namespace).Get(ctx, o.Secret, metav1.GetOptions{})
	if err != nil {
		return false, fmt.Errorf("get secret %s/%s: %w", o.Namespace, o.Secret, err)
	}
	if _, ok := secret.Data[o.User]; ok {
		return false, nil
	}

	password, err := randomPassword()
	if err != nil {
		return false, err
	}
	// A merge patch adds only this key, so users added by hand are left alone.
	patch, err := json.Marshal(map[string]any{
		"data": map[string]string{o.User: base64.StdEncoding.EncodeToString([]byte(password))},
	})
	if err != nil {
		return false, err
	}
	if _, err := cs.CoreV1().Secrets(o.Namespace).Patch(ctx, o.Secret, types.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
		return false, fmt.Errorf("add user %q to secret %s/%s: %w", o.User, o.Namespace, o.Secret, err)
	}

	if o.Deployment == "" {
		return true, nil
	}
	restart, err := json.Marshal(map[string]any{
		"spec": map[string]any{"template": map[string]any{"metadata": map[string]any{
			"annotations": map[string]string{RestartAnnotation: now.UTC().Format(time.RFC3339)},
		}}},
	})
	if err != nil {
		return true, err
	}
	if _, err := cs.AppsV1().Deployments(o.Namespace).Patch(ctx, o.Deployment, types.StrategicMergePatchType, restart, metav1.PatchOptions{}); err != nil {
		return true, fmt.Errorf("restart deployment %s/%s: %w", o.Namespace, o.Deployment, err)
	}
	return true, nil
}

// randomPassword returns 32 random bytes as URL-safe base64 (43 characters, no padding),
// which mosquitto_passwd accepts without quoting issues.
func randomPassword() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate password: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
