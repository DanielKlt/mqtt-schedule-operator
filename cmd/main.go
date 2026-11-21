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

package main

import (
	"context"
	"crypto/tls"
	"flag"
	"os"
	"time"
	_ "time/tzdata" // zone database for PlugSchedule spec.timeZone in the distroless image

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	_ "k8s.io/client-go/plugin/pkg/client/auth"

	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	heatingv1alpha1 "github.com/danielklt/mqtt-schedule-operator/api/heating/v1alpha1"
	powerv1alpha1 "github.com/danielklt/mqtt-schedule-operator/api/power/v1alpha1"
	heatingcontroller "github.com/danielklt/mqtt-schedule-operator/internal/controller/heating"
	powercontroller "github.com/danielklt/mqtt-schedule-operator/internal/controller/power"
	"github.com/danielklt/mqtt-schedule-operator/internal/mqtt"
	"github.com/danielklt/mqtt-schedule-operator/internal/mqttuser"
	// +kubebuilder:scaffold:imports
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	utilruntime.Must(heatingv1alpha1.AddToScheme(scheme))
	utilruntime.Must(powerv1alpha1.AddToScheme(scheme))
	// +kubebuilder:scaffold:scheme
}

// nolint:gocyclo
func main() {
	var metricsAddr string
	var metricsCertPath, metricsCertName, metricsCertKey string
	var webhookCertPath, webhookCertName, webhookCertKey string
	var webhookPort int
	var enableLeaderElection bool
	var probeAddr string
	var secureMetrics bool
	var enableHTTP2 bool
	var tlsOpts []func(*tls.Config)
	flag.StringVar(&metricsAddr, "metrics-bind-address", "0", "The address the metrics endpoint binds to. "+
		"Use :8443 for HTTPS or :8080 for HTTP, or leave as 0 to disable the metrics service.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flag.BoolVar(&secureMetrics, "metrics-secure", true,
		"If set, the metrics endpoint is served securely via HTTPS. Use --metrics-secure=false to use HTTP instead.")
	flag.StringVar(&webhookCertPath, "webhook-cert-path", "", "The directory that contains the webhook certificate.")
	flag.StringVar(&webhookCertName, "webhook-cert-name", "tls.crt", "The name of the webhook certificate file.")
	flag.StringVar(&webhookCertKey, "webhook-cert-key", "tls.key", "The name of the webhook key file.")
	flag.IntVar(&webhookPort, "webhook-port", 9443, "Port the webhook server listens on. "+
		"Defaults to 9443. Set -1 to disable the webhook server.")
	flag.StringVar(&metricsCertPath, "metrics-cert-path", "",
		"The directory that contains the metrics server certificate.")
	flag.StringVar(&metricsCertName, "metrics-cert-name", "tls.crt", "The name of the metrics server certificate file.")
	flag.StringVar(&metricsCertKey, "metrics-cert-key", "tls.key", "The name of the metrics server key file.")
	flag.BoolVar(&enableHTTP2, "enable-http2", false,
		"If set, HTTP/2 will be enabled for the metrics and webhook servers")
	var mqttBroker, z2mBaseTopic string
	var resyncInterval time.Duration
	flag.StringVar(&mqttBroker, "mqtt-broker", envOr("MQTT_BROKER", "tcp://mosquitto.home-system.svc.cluster.local:1883"),
		"MQTT broker URL (env MQTT_BROKER). Credentials come from MQTT_USERNAME and MQTT_PASSWORD.")
	flag.StringVar(&z2mBaseTopic, "z2m-base-topic", envOr("Z2M_BASE_TOPIC", "zigbee2mqtt"),
		"zigbee2mqtt base topic (env Z2M_BASE_TOPIC).")
	flag.DurationVar(&resyncInterval, "resync-interval", 6*time.Hour,
		"Re-publish every schedule after this interval even if nothing changed.")
	var userOpts mqttuser.Options
	flag.StringVar(&userOpts.User, "ensure-mqtt-user", "",
		"Job mode: add this MQTT user with a random password to the users Secret if missing, restart Mosquitto, and exit.")
	flag.StringVar(&userOpts.Secret, "mqtt-users-secret", "mosquitto-users", "Job mode: Mosquitto users Secret.")
	flag.StringVar(&userOpts.Deployment, "mosquitto-deployment", "mosquitto",
		"Job mode: Mosquitto Deployment to restart after adding a user.")
	flag.StringVar(&userOpts.Namespace, "mosquitto-namespace", envOr("POD_NAMESPACE", "home-system"),
		"Job mode: namespace of the users Secret and the Mosquitto Deployment (env POD_NAMESPACE).")
	opts := zap.Options{
		Development: true,
	}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	if userOpts.User != "" {
		os.Exit(ensureMQTTUser(userOpts))
	}

	// if the enable-http2 flag is false (the default), http/2 should be disabled
	// due to its vulnerabilities. More specifically, disabling http/2 will
	// prevent from being vulnerable to the HTTP/2 Stream Cancellation and
	// Rapid Reset CVEs. For more information see:
	// - https://github.com/advisories/GHSA-qppj-fm5r-hxr3
	// - https://github.com/advisories/GHSA-4374-p667-p6c8
	disableHTTP2 := func(c *tls.Config) {
		setupLog.Info("Disabling HTTP/2")
		c.NextProtos = []string{"http/1.1"}
	}

	if !enableHTTP2 {
		tlsOpts = append(tlsOpts, disableHTTP2)
	}

	// Initial webhook TLS options
	webhookTLSOpts := tlsOpts
	webhookServerOptions := webhook.Options{
		TLSOpts: webhookTLSOpts,
		Port:    webhookPort,
	}

	if len(webhookCertPath) > 0 {
		setupLog.Info("Initializing webhook certificate watcher using provided certificates",
			"webhook-cert-path", webhookCertPath, "webhook-cert-name", webhookCertName, "webhook-cert-key", webhookCertKey)

		webhookServerOptions.CertDir = webhookCertPath
		webhookServerOptions.CertName = webhookCertName
		webhookServerOptions.KeyName = webhookCertKey
	}

	webhookServer := webhook.NewServer(webhookServerOptions)

	// Metrics endpoint is enabled in 'config/default/kustomization.yaml'. The Metrics options configure the server.
	// More info:
	// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.25.0/pkg/metrics/server
	// - https://book.kubebuilder.io/reference/metrics.html
	metricsServerOptions := metricsserver.Options{
		BindAddress:   metricsAddr,
		SecureServing: secureMetrics,
		TLSOpts:       tlsOpts,
	}

	if secureMetrics {
		// FilterProvider is used to protect the metrics endpoint with authn/authz.
		// These configurations ensure that only authorized users and service accounts
		// can access the metrics endpoint. The RBAC are configured in 'config/rbac/kustomization.yaml'. More info:
		// https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.25.0/pkg/metrics/filters#WithAuthenticationAndAuthorization
		metricsServerOptions.FilterProvider = filters.WithAuthenticationAndAuthorization
	}

	// If the certificate is not specified, controller-runtime will automatically
	// generate self-signed certificates for the metrics server. While convenient for development and testing,
	// this setup is not recommended for production.
	//
	// TODO(user): If you enable certManager, uncomment the following lines:
	// - [METRICS-WITH-CERTS] at config/default/kustomization.yaml to generate and use certificates
	// managed by cert-manager for the metrics server.
	// - [PROMETHEUS-WITH-CERTS] at config/prometheus/kustomization.yaml for TLS certification.
	if len(metricsCertPath) > 0 {
		setupLog.Info("Initializing metrics certificate watcher using provided certificates",
			"metrics-cert-path", metricsCertPath, "metrics-cert-name", metricsCertName, "metrics-cert-key", metricsCertKey)

		metricsServerOptions.CertDir = metricsCertPath
		metricsServerOptions.CertName = metricsCertName
		metricsServerOptions.KeyName = metricsCertKey
	}

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsServerOptions,
		WebhookServer:          webhookServer,
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "06c0d040.home",
		// LeaderElectionReleaseOnCancel defines if the leader should step down voluntarily
		// when the Manager ends. This requires the binary to immediately end when the
		// Manager is stopped, otherwise, this setting is unsafe. Setting this significantly
		// speeds up voluntary leader transitions as the new leader don't have to wait
		// LeaseDuration time first.
		//
		// In the default scaffold provided, the program ends immediately after
		// the manager stops, so would be fine to enable this option. However,
		// if you are doing or is intended to do any operation such as perform cleanups
		// after the manager stops then its usage might be unsafe.
		// LeaderElectionReleaseOnCancel: true,
	})
	if err != nil {
		setupLog.Error(err, "Failed to start manager")
		os.Exit(1)
	}

	hostname, _ := os.Hostname()
	mqttClient := mqtt.New(mqtt.Config{
		Broker:    mqttBroker,
		Username:  os.Getenv("MQTT_USERNAME"),
		Password:  os.Getenv("MQTT_PASSWORD"),
		ClientID:  "mqtt-schedule-operator-" + hostname,
		BaseTopic: z2mBaseTopic,
	}, ctrl.Log.WithName("mqtt"))
	// Device state updates re-trigger the schedules that list the device. The buffer
	// absorbs bursts; a dropped event is caught by the next resync.
	// One channel per controller: a channel source hands each event to one consumer only.
	heatingEvents := make(chan event.GenericEvent, 100)
	plugEvents := make(chan event.GenericEvent, 100)
	mqttClient.OnState = func(device string) {
		for _, ch := range []chan event.GenericEvent{heatingEvents, plugEvents} {
			select {
			case ch <- heatingcontroller.DeviceEvent(device):
			default:
			}
		}
	}
	if err := mqttClient.Connect(); err != nil {
		setupLog.Error(err, "Failed to connect to MQTT broker", "broker", mqttBroker)
		os.Exit(1)
	}
	defer mqttClient.Disconnect()

	if err := (&heatingcontroller.HeatingScheduleReconciler{
		Client:         mgr.GetClient(),
		Scheme:         mgr.GetScheme(),
		Devices:        mqttClient,
		ResyncInterval: resyncInterval,
		DeviceEvents:   heatingEvents,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "heatingschedule")
		os.Exit(1)
	}
	if err := (&powercontroller.PlugScheduleReconciler{
		Client:       mgr.GetClient(),
		Scheme:       mgr.GetScheme(),
		Devices:      mqttClient,
		DeviceEvents: plugEvents,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "power-plugschedule")
		os.Exit(1)
	}
	// +kubebuilder:scaffold:builder

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "Failed to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("mqtt", mqttClient.Ready); err != nil {
		setupLog.Error(err, "Failed to set up ready check")
		os.Exit(1)
	}

	setupLog.Info("Starting manager")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "Failed to run manager")
		os.Exit(1)
	}
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// ensureMQTTUser runs the --ensure-mqtt-user Job mode and returns the process exit code.
func ensureMQTTUser(o mqttuser.Options) int {
	log := ctrl.Log.WithName("ensure-mqtt-user")
	cfg, err := ctrl.GetConfig()
	if err != nil {
		log.Error(err, "Failed to load Kubernetes config")
		return 1
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		log.Error(err, "Failed to create Kubernetes client")
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	created, err := mqttuser.Ensure(ctx, cs, o, time.Now())
	if err != nil {
		log.Error(err, "Failed to ensure MQTT user", "user", o.User)
		return 1
	}
	if created {
		log.Info("Added MQTT user and restarted Mosquitto", "user", o.User,
			"secret", o.Namespace+"/"+o.Secret, "deployment", o.Deployment)
	} else {
		log.Info("MQTT user already exists, nothing to do", "user", o.User)
	}
	return 0
}
