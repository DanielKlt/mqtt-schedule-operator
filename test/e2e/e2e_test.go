//go:build e2e
// +build e2e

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

package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/danielklt/mqtt-schedule-operator/test/utils"
)

// namespace where the project is deployed in (config/default sets it)
const namespace = "home-system"

// mqttFixtures deploys a Mosquitto broker and a fake TRV into the namespace
const mqttFixtures = "test/e2e/testdata/mosquitto.yaml"

// ensureMQTTUserJob is the Job that adds the operator's user to the mosquitto-users Secret
const ensureMQTTUserJob = "mqtt-schedule-operator-ensure-mqtt-user"

// serviceAccountName created for the project
const serviceAccountName = "mqtt-schedule-operator-controller-manager"

// metricsServiceName is the name of the metrics service of the project
const metricsServiceName = "mqtt-schedule-operator-controller-manager-metrics-service"

// metricsRoleBindingName is the name of the RBAC that will be created to allow get the metrics data
const metricsRoleBindingName = "mqtt-schedule-operator-metrics-binding"

var _ = Describe("Manager", Ordered, func() {
	var controllerPodName string

	// Before running the tests, set up the environment by creating the namespace,
	// enforce the restricted security policy to the namespace, installing CRDs,
	// and deploying the controller.
	BeforeAll(func() {
		By("creating manager namespace")
		cmd := exec.Command("kubectl", "create", "ns", namespace)
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred(), "Failed to create namespace")

		By("labeling the namespace to enforce the restricted security policy")
		cmd = exec.Command("kubectl", "label", "--overwrite", "ns", namespace,
			"pod-security.kubernetes.io/enforce=restricted")
		_, err = utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred(), "Failed to label namespace with restricted policy")

		By("deploying the MQTT broker and the fake TRV")
		cmd = exec.Command("kubectl", "apply", "-n", namespace, "-f", mqttFixtures)
		_, err = utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred(), "Failed to deploy the MQTT fixtures")
		waitForRollout("mosquitto")

		By("installing CRDs")
		cmd = exec.Command("make", "install")
		_, err = utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred(), "Failed to install CRDs")

		By("deploying the controller-manager")
		cmd = exec.Command("make", "deploy", fmt.Sprintf("IMG=%s", managerImage))
		_, err = utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred(), "Failed to deploy the controller-manager")

		By("waiting for the ensure-mqtt-user Job to create the operator's MQTT user")
		cmd = exec.Command("kubectl", "wait", "-n", namespace, "--for=condition=complete",
			"job/"+ensureMQTTUserJob, "--timeout=3m")
		_, err = utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred(), "ensure-mqtt-user Job did not complete")

		By("checking that the Job added the schedule-operator user to mosquitto-users")
		cmd = exec.Command("kubectl", "get", "secret", "mosquitto-users", "-n", namespace,
			"-o", "jsonpath={.data.schedule-operator}")
		password, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())
		Expect(password).NotTo(BeEmpty(), "schedule-operator user missing from mosquitto-users")

		// The Job restarts Mosquitto after adding a user.
		waitForRollout("mosquitto")
		waitForRollout("fake-trv")
	})

	// After all tests have been executed, clean up by undeploying the controller, uninstalling CRDs,
	// and deleting the namespace.
	AfterAll(func() {
		By("cleaning up the curl pod for metrics")
		cmd := exec.Command("kubectl", "delete", "pod", "curl-metrics", "-n", namespace)
		_, _ = utils.Run(cmd)

		By("undeploying the controller-manager")
		cmd = exec.Command("make", "undeploy")
		_, _ = utils.Run(cmd)

		By("uninstalling CRDs")
		cmd = exec.Command("make", "uninstall")
		_, _ = utils.Run(cmd)

		By("removing manager namespace")
		cmd = exec.Command("kubectl", "delete", "ns", namespace)
		_, _ = utils.Run(cmd)
	})

	// After each test, check for failures and collect logs, events,
	// and pod descriptions for debugging.
	AfterEach(func() {
		specReport := CurrentSpecReport()
		if specReport.Failed() {
			By("Fetching controller manager pod logs")
			cmd := exec.Command("kubectl", "logs", controllerPodName, "-n", namespace)
			controllerLogs, err := utils.Run(cmd)
			if err == nil {
				_, _ = fmt.Fprintf(GinkgoWriter, "Controller logs:\n %s", controllerLogs)
			} else {
				_, _ = fmt.Fprintf(GinkgoWriter, "Failed to get Controller logs: %s", err)
			}

			By("Fetching Kubernetes events")
			cmd = exec.Command("kubectl", "get", "events", "-n", namespace, "--sort-by=.lastTimestamp")
			eventsOutput, err := utils.Run(cmd)
			if err == nil {
				_, _ = fmt.Fprintf(GinkgoWriter, "Kubernetes events:\n%s", eventsOutput)
			} else {
				_, _ = fmt.Fprintf(GinkgoWriter, "Failed to get Kubernetes events: %s", err)
			}

			By("Fetching MQTT fixture pods and Mosquitto logs")
			cmd = exec.Command("kubectl", "get", "pods", "-n", namespace, "-o", "wide")
			if out, err := utils.Run(cmd); err == nil {
				_, _ = fmt.Fprintf(GinkgoWriter, "Pods:\n%s", out)
			}
			for _, args := range [][]string{
				{"logs", "deployment/mosquitto", "-n", namespace, "--tail=100"},
				{"logs", "deployment/mosquitto", "-n", namespace, "--previous", "--tail=100"},
				{"describe", "pods", "-l", "app=mosquitto", "-n", namespace},
			} {
				cmd = exec.Command("kubectl", args...)
				out, _ := utils.Run(cmd)
				_, _ = fmt.Fprintf(GinkgoWriter, "kubectl %s:\n%s\n", strings.Join(args, " "), out)
			}

			By("Fetching fake TRV logs")
			cmd = exec.Command("kubectl", "logs", "deployment/fake-trv", "-n", namespace)
			if out, err := utils.Run(cmd); err == nil {
				_, _ = fmt.Fprintf(GinkgoWriter, "Fake TRV logs:\n%s", out)
			}

			By("Fetching HeatingSchedules")
			cmd = exec.Command("kubectl", "get", "heatingschedules", "-n", namespace, "-o", "yaml")
			if out, err := utils.Run(cmd); err == nil {
				_, _ = fmt.Fprintf(GinkgoWriter, "HeatingSchedules:\n%s", out)
			}

			By("Fetching PlugSchedules")
			cmd = exec.Command("kubectl", "get", "plugschedules", "-n", namespace, "-o", "yaml")
			if out, err := utils.Run(cmd); err == nil {
				_, _ = fmt.Fprintf(GinkgoWriter, "PlugSchedules:\n%s", out)
			}

			By("Fetching curl-metrics logs")
			cmd = exec.Command("kubectl", "logs", "curl-metrics", "-n", namespace)
			metricsOutput, err := utils.Run(cmd)
			if err == nil {
				_, _ = fmt.Fprintf(GinkgoWriter, "Metrics logs:\n %s", metricsOutput)
			} else {
				_, _ = fmt.Fprintf(GinkgoWriter, "Failed to get curl-metrics logs: %s", err)
			}

			By("Fetching controller manager pod description")
			cmd = exec.Command("kubectl", "describe", "pod", controllerPodName, "-n", namespace)
			podDescription, err := utils.Run(cmd)
			if err == nil {
				fmt.Println("Pod description:\n", podDescription)
			} else {
				fmt.Println("Failed to describe controller pod")
			}
		}
	})

	SetDefaultEventuallyTimeout(2 * time.Minute)
	SetDefaultEventuallyPollingInterval(time.Second)

	Context("Manager", func() {
		It("should run successfully", func() {
			By("validating that the controller-manager pod is running as expected")
			verifyControllerUp := func(g Gomega) {
				By("getting the name of the controller-manager pod")
				cmd := exec.Command("kubectl", "get",
					"pods", "-l", "control-plane=controller-manager",
					"-o", "go-template={{ range .items }}"+
						"{{ if not .metadata.deletionTimestamp }}"+
						"{{ .metadata.name }}"+
						"{{ \"\\n\" }}{{ end }}{{ end }}",
					"-n", namespace,
				)

				podOutput, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred(), "Failed to retrieve controller-manager pod information")
				podNames := utils.GetNonEmptyLines(podOutput)
				g.Expect(podNames).To(HaveLen(1), "expected 1 controller pod running")
				controllerPodName = podNames[0]
				g.Expect(controllerPodName).To(ContainSubstring("controller-manager"))

				By("validating the pod's status")
				cmd = exec.Command("kubectl", "get",
					"pods", controllerPodName, "-o", "jsonpath={.status.phase}",
					"-n", namespace,
				)
				output, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(output).To(Equal("Running"), "Incorrect controller-manager pod status")
			}
			Eventually(verifyControllerUp).Should(Succeed())
		})

		It("should ensure the metrics endpoint is serving metrics", func() {
			By("creating a ClusterRoleBinding for the service account to allow access to metrics")
			cmd := exec.Command("kubectl", "create", "clusterrolebinding", metricsRoleBindingName,
				"--clusterrole=mqtt-schedule-operator-metrics-reader",
				fmt.Sprintf("--serviceaccount=%s:%s", namespace, serviceAccountName),
			)
			_, err := utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred(), "Failed to create ClusterRoleBinding")

			By("validating that the metrics service is available")
			cmd = exec.Command("kubectl", "get", "service", metricsServiceName, "-n", namespace)
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred(), "Metrics service should exist")

			By("getting the service account token")
			token, err := serviceAccountToken()
			Expect(err).NotTo(HaveOccurred())
			Expect(token).NotTo(BeEmpty())

			By("ensuring the controller pod is ready")
			verifyControllerPodReady := func(g Gomega) {
				cmd := exec.Command("kubectl", "get", "pod", controllerPodName, "-n", namespace,
					"-o", "jsonpath={.status.conditions[?(@.type=='Ready')].status}")
				output, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(output).To(Equal("True"), "Controller pod not ready")
			}
			Eventually(verifyControllerPodReady, 3*time.Minute, time.Second).Should(Succeed())

			By("verifying that the controller manager is serving the metrics server")
			verifyMetricsServerStarted := func(g Gomega) {
				cmd := exec.Command("kubectl", "logs", controllerPodName, "-n", namespace)
				output, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(output).To(ContainSubstring("Serving metrics server"),
					"Metrics server not yet started")
			}
			Eventually(verifyMetricsServerStarted, 3*time.Minute, time.Second).Should(Succeed())

			// +kubebuilder:scaffold:e2e-metrics-webhooks-readiness

			By("creating the curl-metrics pod to access the metrics endpoint")
			cmd = exec.Command("kubectl", "run", "curl-metrics", "--restart=Never",
				"--namespace", namespace,
				"--image=curlimages/curl:latest",
				"--overrides",
				fmt.Sprintf(`{
					"spec": {
						"containers": [{
							"name": "curl",
							"image": "curlimages/curl:latest",
							"command": ["/bin/sh", "-c"],
							"args": [
								"for i in $(seq 1 30); do curl -v -k -H 'Authorization: Bearer %s' https://%s.%s.svc.cluster.local:8443/metrics && exit 0 || sleep 2; done; exit 1"
							],
							"securityContext": {
								"readOnlyRootFilesystem": true,
								"allowPrivilegeEscalation": false,
								"capabilities": {
									"drop": ["ALL"]
								},
								"runAsNonRoot": true,
								"runAsUser": 1000,
								"seccompProfile": {
									"type": "RuntimeDefault"
								}
							}
						}],
						"serviceAccountName": "%s"
					}
				}`, token, metricsServiceName, namespace, serviceAccountName))
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred(), "Failed to create curl-metrics pod")

			By("waiting for the curl-metrics pod to complete.")
			verifyCurlUp := func(g Gomega) {
				cmd := exec.Command("kubectl", "get", "pods", "curl-metrics",
					"-o", "jsonpath={.status.phase}",
					"-n", namespace)
				output, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(output).To(Equal("Succeeded"), "curl pod in wrong status")
			}
			Eventually(verifyCurlUp, 5*time.Minute).Should(Succeed())

			By("getting the metrics by checking curl-metrics logs")
			verifyMetricsAvailable := func(g Gomega) {
				metricsOutput, err := getMetricsOutput()
				g.Expect(err).NotTo(HaveOccurred(), "Failed to retrieve logs from curl pod")
				g.Expect(metricsOutput).NotTo(BeEmpty())
				g.Expect(metricsOutput).To(ContainSubstring("< HTTP/1.1 200 OK"))
			}
			Eventually(verifyMetricsAvailable, 2*time.Minute).Should(Succeed())
		})

		// +kubebuilder:scaffold:e2e-webhooks-checks

	})

	Context("HeatingSchedule", func() {
		const (
			hsName   = "e2e-living-room"
			device   = "e2e_heater"
			setTopic = "zigbee2mqtt/" + device + "/set"
			monday   = "00:00/17 06:30/21 08:00/17"
		)

		It("should have a fake TRV listening for zigbee2mqtt commands", func() {
			// Proves the fake TRV is subscribed before the operator publishes anything;
			// the operator ignores the echoed state because it carries no TRV fields.
			Eventually(func(g Gomega) {
				cmd := exec.Command("kubectl", "exec", "-n", namespace, "deployment/mosquitto", "--",
					"mosquitto_pub", "-h", "localhost", "-t", "zigbee2mqtt/e2e_probe/set", "-m", "{}")
				_, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(fakeTRVLogs()).To(ContainSubstring("received zigbee2mqtt/e2e_probe/set"))
			}).Should(Succeed())
		})

		It("should publish the schedule to the device and become Ready", func() {
			By("creating the HeatingSchedule")
			Expect(applyManifest(heatingSchedule(hsName, device, 17))).To(Succeed())

			By("waiting for the Ready condition")
			Eventually(func(g Gomega) {
				g.Expect(hsField(hsName, `{.status.conditions[?(@.type=="Ready")].status}`)).To(Equal("True"))
				g.Expect(hsField(hsName, `{.status.conditions[?(@.type=="Ready")].reason}`)).To(Equal("Applied"))
				g.Expect(hsField(hsName, "{.status.observedGeneration}")).To(Equal(hsField(hsName, "{.metadata.generation}")))
			}).Should(Succeed())

			By("checking the computed schedule in the status")
			Expect(hsField(hsName, "{.status.schedule.monday}")).To(Equal(monday))
			Expect(hsField(hsName, "{.status.schedule.sunday}")).To(Equal("00:00/17"))

			By("checking the TRV received the schedule and mode over MQTT")
			Eventually(func(g Gomega) {
				logs := fakeTRVLogs()
				g.Expect(logs).To(ContainSubstring("received " + setTopic))
				g.Expect(logs).To(ContainSubstring(`"system_mode":"auto"`))
				g.Expect(logs).To(ContainSubstring(`"weekly_schedule_monday":"` + monday + `"`))
			}).Should(Succeed())
		})

		It("should report the device in sync once it reports the schedule back", func() {
			Eventually(func(g Gomega) {
				g.Expect(hsField(hsName, "{.status.devices[0].name}")).To(Equal(device))
				g.Expect(hsField(hsName, "{.status.devices[0].inSync}")).To(Equal("true"))
				g.Expect(hsField(hsName, "{.status.devices[0].lastSeen}")).NotTo(BeEmpty())
			}).Should(Succeed())
		})

		It("should switch a plug to the scheduled state and report it in sync", func() {
			// No rules and defaultState ON: the plug is switched on once and the fake device
			// echoes {"state":"ON"} back as its state.
			const name, plug = "e2e-plug", "e2e_plug"
			Expect(applyManifest(fmt.Sprintf(`apiVersion: power.home/v1alpha1
kind: PlugSchedule
metadata:
  name: %s
  namespace: %s
spec:
  devices: [%s]
  defaultState: "ON"
`, name, namespace, plug))).To(Succeed())

			psField := func(jsonpath string) string {
				cmd := exec.Command("kubectl", "get", "plugschedule", name, "-n", namespace, "-o", "jsonpath="+jsonpath)
				out, _ := utils.Run(cmd)
				return out
			}
			Eventually(func(g Gomega) {
				g.Expect(psField(`{.status.conditions[?(@.type=="Ready")].reason}`)).To(Equal("Applied"))
				g.Expect(psField("{.status.desiredState}")).To(Equal("ON"))
				g.Expect(fakeTRVLogs()).To(ContainSubstring(`received zigbee2mqtt/` + plug + `/set {"state":"ON"}`))
				g.Expect(psField("{.status.devices[0].state}")).To(Equal("ON"))
				g.Expect(psField("{.status.devices[0].inSync}")).To(Equal("true"))
			}).Should(Succeed())

			cmd := exec.Command("kubectl", "delete", "plugschedule", name, "-n", namespace)
			_, err := utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should reject out-of-range temperatures through CRD validation", func() {
			err := applyManifest(heatingSchedule("e2e-too-hot", "e2e_too_hot", 50))
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("defaultTemperature"))
		})

		It("should report InvalidSchedule for overlapping rules", func() {
			const name = "e2e-overlap"
			Expect(applyManifest(fmt.Sprintf(`apiVersion: heating.home/v1alpha1
kind: HeatingSchedule
metadata:
  name: %s
  namespace: %s
spec:
  devices: [e2e_overlap]
  defaultTemperature: 17
  rules:
    - {days: [Mon], from: "06:00", to: "09:00", temperature: 21}
    - {days: [Mon], from: "08:00", to: "10:00", temperature: 20}
`, name, namespace))).To(Succeed())

			Eventually(func(g Gomega) {
				g.Expect(hsField(name, `{.status.conditions[?(@.type=="Ready")].status}`)).To(Equal("False"))
				g.Expect(hsField(name, `{.status.conditions[?(@.type=="Ready")].reason}`)).To(Equal("InvalidSchedule"))
				g.Expect(hsField(name, `{.status.conditions[?(@.type=="Ready")].message}`)).To(ContainSubstring("overlap"))
			}).Should(Succeed())
			Expect(fakeTRVLogs()).NotTo(ContainSubstring("zigbee2mqtt/e2e_overlap/set"))

			cmd := exec.Command("kubectl", "delete", "heatingschedule", name, "-n", namespace)
			_, err := utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should leave the devices alone while suspended", func() {
			patchHS(hsName, `{"spec":{"suspend":true}}`)
			Eventually(func(g Gomega) {
				g.Expect(hsField(hsName, `{.status.conditions[?(@.type=="Ready")].status}`)).To(Equal("False"))
				g.Expect(hsField(hsName, `{.status.conditions[?(@.type=="Ready")].reason}`)).To(Equal("Suspended"))
			}).Should(Succeed())
		})

		It("should pause until spec.pausedUntil and re-apply the schedule afterwards", func() {
			published := strings.Count(fakeTRVLogs(), "received "+setTopic)
			pausedUntil := time.Now().Add(20 * time.Second).UTC().Format(time.RFC3339)

			By("pausing the schedule")
			patchHS(hsName, fmt.Sprintf(`{"spec":{"suspend":false,"pausedUntil":%q}}`, pausedUntil))
			Eventually(func(g Gomega) {
				g.Expect(hsField(hsName, `{.status.conditions[?(@.type=="Ready")].reason}`)).To(Equal("Paused"))
			}).Should(Succeed())
			Expect(strings.Count(fakeTRVLogs(), "received "+setTopic)).To(Equal(published),
				"operator wrote to the device while paused")

			By("waiting for the pause to end")
			Eventually(func(g Gomega) {
				g.Expect(hsField(hsName, `{.status.conditions[?(@.type=="Ready")].reason}`)).To(Equal("Applied"))
				g.Expect(strings.Count(fakeTRVLogs(), "received "+setTopic)).To(BeNumerically(">", published))
			}).Should(Succeed())
		})
	})
})

// waitForRollout waits until the named Deployment in the test namespace is fully rolled out.
func waitForRollout(deployment string) {
	By("waiting for the " + deployment + " Deployment to roll out")
	cmd := exec.Command("kubectl", "rollout", "status", "deployment/"+deployment,
		"-n", namespace, "--timeout=3m")
	_, err := utils.Run(cmd)
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "Deployment %s did not roll out", deployment)
}

// heatingSchedule returns a HeatingSchedule manifest with one weekday morning rule.
func heatingSchedule(name, device string, defaultTemperature float64) string {
	return fmt.Sprintf(`apiVersion: heating.home/v1alpha1
kind: HeatingSchedule
metadata:
  name: %s
  namespace: %s
spec:
  devices: [%s]
  defaultTemperature: %v
  rules:
    - days: [Mon, Tue, Wed, Thu, Fri]
      from: "06:30"
      to: "08:00"
      temperature: 21
`, name, namespace, device, defaultTemperature)
}

// applyManifest applies a YAML manifest with kubectl.
func applyManifest(manifest string) error {
	cmd := exec.Command("kubectl", "apply", "-f", "-")
	cmd.Stdin = strings.NewReader(manifest)
	_, err := utils.Run(cmd)
	return err
}

// hsField returns a jsonpath field of a HeatingSchedule, or "" if it cannot be read.
func hsField(name, jsonpath string) string {
	cmd := exec.Command("kubectl", "get", "heatingschedule", name, "-n", namespace, "-o", "jsonpath="+jsonpath)
	out, err := utils.Run(cmd)
	if err != nil {
		return ""
	}
	return out
}

// patchHS merge-patches a HeatingSchedule.
func patchHS(name, patch string) {
	cmd := exec.Command("kubectl", "patch", "heatingschedule", name, "-n", namespace, "--type=merge", "-p", patch)
	_, err := utils.Run(cmd)
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
}

// fakeTRVLogs returns everything the fake TRV received, or "" if the logs cannot be read.
func fakeTRVLogs() string {
	cmd := exec.Command("kubectl", "logs", "deployment/fake-trv", "-n", namespace)
	out, err := utils.Run(cmd)
	if err != nil {
		return ""
	}
	return out
}

// serviceAccountToken returns a token for the specified service account in the given namespace.
// It uses the Kubernetes TokenRequest API to generate a token by directly sending a request
// and parsing the resulting token from the API response.
func serviceAccountToken() (string, error) {
	const tokenRequestRawString = `{
		"apiVersion": "authentication.k8s.io/v1",
		"kind": "TokenRequest"
	}`

	By("creating temporary file to store the token request")
	secretName := fmt.Sprintf("%s-token-request", serviceAccountName)
	tokenRequestFile := filepath.Join("/tmp", secretName)
	err := os.WriteFile(tokenRequestFile, []byte(tokenRequestRawString), os.FileMode(0o644))
	if err != nil {
		return "", err
	}

	var out string
	verifyTokenCreation := func(g Gomega) {
		By("executing kubectl command to create the token")
		cmd := exec.Command("kubectl", "create", "--raw", fmt.Sprintf(
			"/api/v1/namespaces/%s/serviceaccounts/%s/token",
			namespace,
			serviceAccountName,
		), "-f", tokenRequestFile)

		output, err := cmd.CombinedOutput()
		g.Expect(err).NotTo(HaveOccurred())

		By("parsing the JSON output to extract the token")
		var token tokenRequest
		err = json.Unmarshal(output, &token)
		g.Expect(err).NotTo(HaveOccurred())

		out = token.Status.Token
	}
	Eventually(verifyTokenCreation).Should(Succeed())

	return out, err
}

// getMetricsOutput retrieves and returns the logs from the curl pod used to access the metrics endpoint.
func getMetricsOutput() (string, error) {
	By("getting the curl-metrics logs")
	cmd := exec.Command("kubectl", "logs", "curl-metrics", "-n", namespace)
	return utils.Run(cmd)
}

// tokenRequest is a simplified representation of the Kubernetes TokenRequest API response,
// containing only the token field that we need to extract.
type tokenRequest struct {
	Status struct {
		Token string `json:"token"`
	} `json:"status"`
}
