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
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	_ "embed"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/types"

	hyperfleetv1alpha1 "github.com/openshift-hyperfleet/hyperfleet-operator/api/v1alpha1"
	"github.com/openshift-hyperfleet/hyperfleet-operator/test/utils"
)

// serviceAccountName created for the project
const serviceAccountName = "hyperfleet-operator-controller-manager"

const (
	apiOperandName        = "hyperfleet-api"
	apiConfigMapName      = "hyperfleet-api-config"
	postgresOperandName   = "hyperfleet-postgres"
	rabbitmqOperandName   = "hyperfleet-rabbitmq"
	postgresSecretName    = "hyperfleet-db"
	postgresTLSSecretName = "e2e-postgres-tls"
)

const (
	getVerb     = "get"
	listVerb    = "list"
	watchVerb   = "watch"
	deleteVerb  = "delete"
	asGroupFlag = "--as-group"
)

// metricsServiceName is the name of the metrics service of the project
const metricsServiceName = "hyperfleet-operator-controller-manager-metrics-service"

// metricsPort is the plain-HTTP port the operator serves /metrics on, per the
// HyperFleet metrics standard.
const metricsPort = "9090"

const (
	metricsServerCertificateSecret = "metrics-server-cert"
	metricsReaderBinding           = "hyperfleet-metrics-e2e-reader"
	metricsReaderRole              = "hyperfleet-operator-metrics-reader"
	metricsCertificateMountPath    = "/tmp/k8s-metrics-server/metrics-certs"
	plainMetricsCurlPod            = "curl-metrics"
	secureMetricsCurlPod           = "curl-secure-metrics"
	metricsCurlImage               = "curlimages/curl:8.16.0"
	invalidBearerTokenLogPattern   = `(?m)^.*Authentication failed[^\n]*"error":\s*"invalid bearer token"`
	activeManagerPodsTemplate      = `go-template={{ range .items }}` +
		`{{ if not .metadata.deletionTimestamp }}` +
		`{{ .metadata.name }}{{ "\n" }}{{ end }}{{ end }}`
)

//go:embed secure_curl_command.txt
var secureMetricsCurlCommand string

const cleanupTimeout = 2 * time.Minute

func requiresExplicitUID() bool {
	if kindMode {
		return true
	}
	out, err := utils.Run(exec.Command("kubectl", "api-resources", "--api-group=security.openshift.io", "-o", "name"))
	Expect(err).NotTo(HaveOccurred())
	return !slices.Contains(strings.Fields(out), "securitycontextconstraints.security.openshift.io")
}

var _ = Describe("gateway-capable first install", Label("gateway-kind"), func() {
	It("bootstraps, reconciles, and garbage collects the gateway", func(ctx SpecContext) {
		if !gatewayKind {
			Skip("gateway-kind is an opt-in test on a disposable clean cluster")
		}
		const (
			route             = "httproute/hyperfleet-gateway"
			signer            = "secret/hyperfleet-wristband-signing-key"
			listenerTLS       = "secret/hyperfleet-gateway-listener-tls"
			gatewayCRD        = "crd/gateways.gateway.networking.k8s.io"
			gatewayDeployment = "deployment/hyperfleet-gateway"
		)
		kubectl := func(args ...string) (string, error) {
			return utils.Run(exec.CommandContext(ctx, "kubectl", append([]string{"-n", namespace}, args...)...))
		}
		must := func(args ...string) string {
			out, err := kubectl(args...)
			Expect(err).NotTo(HaveOccurred())
			return strings.TrimSpace(out)
		}
		uid := func(resource string) (string, error) {
			return kubectl("get", resource, "--ignore-not-found", "-o", "jsonpath={.metadata.uid}")
		}
		deleteAndWaitForReplacement := func(resource, oldUID string) {
			GinkgoHelper()
			must(deleteVerb, resource, "--timeout=60s")
			Eventually(ctx, uid).WithArguments(resource).WithTimeout(2*time.Minute).
				Should(And(Not(BeEmpty()), Not(Equal(oldUID))), "%s was not recreated", resource)
		}

		By("bootstrapping before the first manager starts, with no preinstalled dependencies")
		cluster := os.Getenv("KIND_CLUSTER")
		Expect(cluster).NotTo(BeEmpty())
		Expect(must("config", "current-context")).To(Equal("kind-" + cluster))
		Expect(must("get", "ns", namespace, "--ignore-not-found", "-o", "name")).To(BeEmpty())
		definitions := []string{gatewayCRD, "crd/certificates.cert-manager.io", "crd/authconfigs.authorino.kuadrant.io"}
		for _, crd := range definitions {
			Expect(must("get", crd, "--ignore-not-found", "-o", "name")).To(BeEmpty())
		}
		_, err := utils.Run(exec.CommandContext(ctx, "make", "deploy", "GATEWAY_PREREQUISITES=true", "BROKER_TYPE=rabbitmq",
			"RELATED_IMAGE_HYPERFLEET_OPERATOR="+kindOperatorImg))
		Expect(err).NotTo(HaveOccurred())
		must("rollout", "status", "deployment/"+serviceAccountName, "--timeout=3m")
		must("wait", "--for=condition=Accepted", "gatewayclass/hyperfleet", "--timeout=60s")
		sharedUID := must("get", gatewayCRD, "-o", "jsonpath={.metadata.uid}")
		Expect(sharedUID).NotTo(BeEmpty())

		By("applying one gateway-enabled config and waiting for real workloads")
		postgres, err := newPostgresFixture(namespace)
		Expect(err).NotTo(HaveOccurred())
		ca := postgres.createTLSFixture([]string{
			postgresOperandName, postgresOperandName + "." + namespace + ".svc"})
		Expect(postgres.create(ctx)).To(Succeed())
		must("patch", "deployment", postgresOperandName, "--type=merge",
			"-p", `{"spec":{"template":{"spec":{"securityContext":{"runAsUser":999,"fsGroup":999}}}}}`)
		must("apply", "-f", "test/e2e/rabbitmq.yaml")
		must("rollout", "status", "deployment/"+postgresOperandName, "--timeout=3m")
		must("rollout", "status", "deployment/"+rabbitmqOperandName, "--timeout=3m")
		createHyperfleetAPIRole()
		postgres.createDatabaseSecret(ca)
		var cr hyperfleetv1alpha1.HyperFleetConfig
		fixture := must("create", "--dry-run=client", "-f", "test/e2e/hyperfleetconfig.yaml", "-o", "json")
		Expect(json.Unmarshal([]byte(fixture), &cr)).To(Succeed())
		cr.Spec.Gateway = &hyperfleetv1alpha1.GatewaySpec{Enabled: true}
		// This lifecycle test uses Kubernetes ServiceAccount auth only.
		Expect(cr.Spec.Authentication.IdentityProviders).NotTo(BeEmpty())
		cr.Spec.Authentication.IdentityProviders[0].Issuer = "https://issuer.invalid"
		payload, err := json.Marshal(cr)
		Expect(err).NotTo(HaveOccurred())
		cmd := exec.CommandContext(ctx, "kubectl", "create", "-f", "-")
		cmd.Stdin = strings.NewReader(string(payload))
		_, err = utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())
		must("wait", "--for=condition=Available", "hyperfleetconfig/cluster", "--timeout=5m")
		must("wait", "--for=condition=Programmed", "gateway/hyperfleet-gateway", "--timeout=60s")
		must("rollout", "status", "deployment/hyperfleet-sentinel-clusters", "--timeout=2m")
		const gatewayStatus = `jsonpath={.status.components[?(@.name=="gateway")].name}`
		Expect(must("get", "hyperfleetconfig/cluster", "-o", gatewayStatus)).To(BeEmpty())
		for _, resource := range []string{listenerTLS, signer} {
			Expect(must("get", resource, "-o", "name")).NotTo(BeEmpty())
		}

		By("repairing drift in the owned route without replacing it")
		const backendName = "jsonpath={.spec.rules[0].backendRefs[0].name}"
		originalName := must("get", route, "-o", backendName)
		Expect(originalName).NotTo(BeEmpty())
		originalRoute, err := uid(route)
		Expect(err).NotTo(HaveOccurred())
		Expect(originalRoute).NotTo(BeEmpty())
		must("patch", route, "--type=json", "-p",
			`[{"op":"replace","path":"/spec/rules/0/backendRefs/0/name","value":"drifted"}]`)
		Eventually(ctx, kubectl).WithArguments("get", route, "-o", backendName).
			WithTimeout(2 * time.Minute).Should(Equal(originalName))
		Expect(uid(route)).To(Equal(originalRoute))

		By("restarting the API without withdrawing the route")
		must("rollout", "restart", "deployment/hyperfleet-api")
		must("rollout", "status", "deployment/hyperfleet-api", "--timeout=3m")
		Expect(uid(route)).To(Equal(originalRoute))

		By("deleting an owned route and waiting for its replacement")
		deleteAndWaitForReplacement(route, originalRoute)
		must("wait", "--for=jsonpath={.status.parents[0].conditions[?(@.type==\"Accepted\")].status}=True", route,
			"--timeout=2m")

		By("verifying Envoy Gateway recreates its generated Deployment")
		originalDeployment, err := uid(gatewayDeployment)
		Expect(err).NotTo(HaveOccurred())
		Expect(originalDeployment).NotTo(BeEmpty())
		deleteAndWaitForReplacement(gatewayDeployment, originalDeployment)
		must("rollout", "status", gatewayDeployment, "--timeout=2m")

		By("deleting the CR and waiting for owned operands and generated children without removing shared prerequisites")
		must("delete", "hyperfleetconfig/cluster", "--timeout=2m")
		for _, resource := range []string{route, "gateway/hyperfleet-gateway", gatewayDeployment,
			"authconfig/hyperfleet-auth", "authorino/authorino", "deployment/authorino", listenerTLS, signer} {
			Eventually(ctx, uid).WithArguments(resource).WithTimeout(2*time.Minute).Should(BeEmpty(), "%s remains", resource)
		}
		Expect(must("get", gatewayCRD, "-o", "jsonpath={.metadata.uid}")).To(Equal(sharedUID))
		must("wait", "--for=condition=Accepted", "gatewayclass/hyperfleet", "--timeout=30s")
	}, SpecTimeout(15*time.Minute))
})

var _ = Describe("hyperfleet-operator", Ordered, func() {
	var controllerPodName string
	var postgres *postgresFixture

	BeforeAll(func() {
		if kindMode {
			By("creating operator namespace")
			cmd := exec.Command("kubectl", "create", "ns", namespace)
			_, err := utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred(), "Failed to create namespace")

			By("installing CRDs")
			cmd = exec.Command("make", "install")
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred(), "Failed to install CRDs")

			By("deploying the operator")
			// The deferred Desire Store component must not require an image at startup.
			cmd = exec.Command("make", "deploy", fmt.Sprintf("OPERATOR_IMG=%s", kindOperatorImg),
				fmt.Sprintf("RELATED_IMAGE_HYPERFLEET_OPERATOR=%s", kindOperatorImg),
				"RELATED_IMAGE_HYPERFLEET_DESIRE_STORE=")
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred(), "Failed to deploy the operator")
		}
	})

	// Clean up test-created resources; in kind mode also undeploy the
	// operator, uninstall CRDs, and remove the namespace.
	AfterAll(func() {
		var cleanupErrors []error
		runCleanup := func(step, command string, args ...string) {
			By(step)
			ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
			defer cancel()
			if _, err := utils.Run(exec.CommandContext(ctx, command, args...)); err != nil {
				cleanupErrors = append(cleanupErrors, fmt.Errorf("%s: %w", step, err))
			}
		}

		runCleanup("cleaning up the HyperFleetConfig singleton",
			"kubectl", "delete", "hyperfleetconfig", "cluster", "--ignore-not-found=true", "--wait=false")
		runCleanup("cleaning up the curl pod for metrics",
			"kubectl", "delete", "pod", plainMetricsCurlPod, "-n", namespace, "--ignore-not-found=true", "--wait=false")
		runCleanup("cleaning up the secure curl pod for metrics",
			"kubectl", "delete", "pod", secureMetricsCurlPod, "-n", namespace, "--ignore-not-found=true", "--wait=false")
		runCleanup("cleaning up the metrics server certificate",
			"kubectl", "delete", "secret", metricsServerCertificateSecret, "-n", namespace,
			"--ignore-not-found=true", "--wait=false")
		if postgres != nil {
			By("cleaning up the PostgreSQL fixture")
			cleanupCtx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
			defer cancel()
			cleanupErrors = append(cleanupErrors, postgres.cleanup(cleanupCtx))
		}
		runCleanup("cleaning up the e2e metrics reader binding",
			"kubectl", "delete", "clusterrolebinding", metricsReaderBinding, "--ignore-not-found=true", "--wait=false")

		if kindMode {
			runCleanup("undeploying the operator",
				"make", "undeploy", "ignore-not-found=true")
			runCleanup("uninstalling CRDs",
				"make", "uninstall", "ignore-not-found=true")
			runCleanup("removing manager namespace",
				"kubectl", "delete", "ns", namespace, "--ignore-not-found=true", "--wait=false")
		}

		Expect(errors.Join(cleanupErrors...)).NotTo(HaveOccurred(), "e2e cleanup failed")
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
			for _, resourceType := range sentinelResourceTypes {
				deployment := sentinelOperandNames(resourceType).Deployment
				cmd = exec.Command("kubectl", "logs", "deployment/"+deployment, "-n", namespace)
				output, logsErr := utils.Run(cmd)
				if logsErr == nil {
					_, _ = fmt.Fprintf(GinkgoWriter, "%s logs:\n%s\n", deployment, output)
				}
			}

			for _, podName := range []string{plainMetricsCurlPod, secureMetricsCurlPod} {
				// A failing spec may not have created its curl pod yet. Only ask for
				// logs when it exists, so diagnostics retain the original failure.
				pod, getErr := utils.Run(exec.Command("kubectl", "get", "pod", podName,
					"-n", namespace, "--ignore-not-found=true", "-o", "name"))
				if getErr != nil || strings.TrimSpace(pod) == "" {
					continue
				}
				metricsOutput, logsErr := utils.Run(exec.Command("kubectl", "logs", podName, "-n", namespace))
				if logsErr == nil {
					_, _ = fmt.Fprintf(GinkgoWriter, "%s logs:\n%s", podName, metricsOutput)
				} else {
					_, _ = fmt.Fprintf(GinkgoWriter, "Failed to get %s logs: %s", podName, logsErr)
				}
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

	When("installing", func() {
		It("should run successfully", func() {
			By("validating that the controller-manager pod is running as expected")
			verifyControllerUp := func(g Gomega) {
				// Get the name of the controller-manager pod
				cmd := exec.Command("kubectl", "get",
					"pods", "-l", "control-plane=controller-manager",
					"-o", activeManagerPodsTemplate,
					"-n", namespace,
				)

				podOutput, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred(), "Failed to retrieve controller-manager pod information")
				podNames := utils.GetNonEmptyLines(podOutput)
				g.Expect(podNames).To(HaveLen(1), "expected 1 controller pod running")
				controllerPodName = podNames[0]
				g.Expect(controllerPodName).To(ContainSubstring("controller-manager"))

				// Validate the pod's status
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
			By("validating that the metrics service is available")
			cmd := exec.Command("kubectl", "get", "service", metricsServiceName, "-n", namespace)
			_, err := utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred(), "Metrics service should exist")

			By("waiting for the metrics endpoint to be ready")
			verifyMetricsEndpointReady := func(g Gomega) {
				cmd := exec.Command("kubectl", "get", "endpoints", metricsServiceName, "-n", namespace)
				output, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(output).To(ContainSubstring(metricsPort), "Metrics endpoint is not ready")
			}
			Eventually(verifyMetricsEndpointReady).Should(Succeed())

			By("verifying that the controller manager is serving the metrics server")
			verifyMetricsServerStarted := func(g Gomega) {
				cmd := exec.Command("kubectl", "logs", controllerPodName, "-n", namespace)
				output, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(output).To(ContainSubstring("controller-runtime.metrics\tServing metrics server"),
					"Metrics server not yet started")
			}
			Eventually(verifyMetricsServerStarted).Should(Succeed())

			By("creating the curl-metrics pod to access the plain-HTTP metrics endpoint")
			cmd = exec.Command("kubectl", "run", plainMetricsCurlPod, "--restart=Never",
				"--namespace", namespace,
				"--image="+metricsCurlImage,
				"--overrides",
				fmt.Sprintf(`{
					"spec": {
						"containers": [{
							"name": "curl",
							"image": %q,
							"command": ["/bin/sh", "-c"],
							"args": ["curl -v http://%s.%s.svc.cluster.local:%s/metrics"],
							"securityContext": {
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
						"serviceAccount": "%s"
					}
				}`, metricsCurlImage, metricsServiceName, namespace, metricsPort, serviceAccountName))
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred(), "Failed to create curl-metrics pod")

			By("waiting for the curl-metrics pod to complete.")
			verifyCurlUp := func(g Gomega) {
				cmd := exec.Command("kubectl", "get", "pods", plainMetricsCurlPod,
					"-o", "jsonpath={.status.phase}",
					"-n", namespace)
				output, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(output).To(Equal("Succeeded"), "curl pod in wrong status")
			}
			Eventually(verifyCurlUp, 5*time.Minute).Should(Succeed())

			By("getting the metrics by checking curl-metrics logs")
			metricsOutput := getMetricsOutput()
			By("verifying the built-in controller-runtime metrics are exposed")
			Expect(metricsOutput).To(ContainSubstring(
				"controller_runtime_reconcile_total",
			))
			By("verifying the operator's custom HyperFleet metrics are exposed")
			Expect(metricsOutput).To(ContainSubstring(
				"hyperfleet_operator_up",
			))
		})

		It("should serve metrics over verified TLS with bearer authentication", func() {
			if !kindMode {
				Skip("secure-metrics test patches the Deployment directly; " +
					"in CI mode OLM owns the Deployment and reverts the change")
			}
			// The secure profile needs a stable serving certificate. Generate a
			// short-lived test CA and a service-DNS certificate here rather than
			// relying on cert-manager being installed in the e2e environment.
			dnsNames := []string{
				fmt.Sprintf("%s.%s.svc", metricsServiceName, namespace),
				fmt.Sprintf("%s.%s.svc.cluster.local", metricsServiceName, namespace),
			}
			caPEM, certPEM, keyPEM, err := generateMetricsServingCertificate(dnsNames, "hyperfleet-e2e-metrics-ca")
			Expect(err).NotTo(HaveOccurred())
			untrustedCAPEM, _, _, err := generateMetricsServingCertificate(dnsNames, "hyperfleet-e2e-untrusted-ca")
			Expect(err).NotTo(HaveOccurred())

			certDir := GinkgoT().TempDir()
			caPath := filepath.Join(certDir, "ca.crt")
			untrustedCAPath := filepath.Join(certDir, "untrusted-ca.crt")
			certPath := filepath.Join(certDir, "tls.crt")
			keyPath := filepath.Join(certDir, "tls.key")
			Expect(os.WriteFile(caPath, caPEM, 0o600)).To(Succeed())
			Expect(os.WriteFile(untrustedCAPath, untrustedCAPEM, 0o600)).To(Succeed())
			Expect(os.WriteFile(certPath, certPEM, 0o600)).To(Succeed())
			Expect(os.WriteFile(keyPath, keyPEM, 0o600)).To(Succeed())

			By("creating the metrics serving-certificate Secret")
			cmd := exec.Command("kubectl", "create", "secret", "generic", metricsServerCertificateSecret,
				"--namespace", namespace,
				"--from-file=ca.crt="+caPath,
				"--from-file=untrusted-ca.crt="+untrustedCAPath,
				"--from-file=tls.crt="+certPath,
				"--from-file=tls.key="+keyPath,
			)
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			By("granting the scrape ServiceAccount access to the protected metrics URL")
			cmd = exec.Command("kubectl", "create", "clusterrolebinding", metricsReaderBinding,
				"--clusterrole="+metricsReaderRole,
				"--serviceaccount="+namespace+":"+serviceAccountName,
			)
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			By("reconfiguring the manager with secure metrics and the mounted serving certificate")
			securePatch := fmt.Sprintf(`[
				{"op":"add","path":"/spec/template/spec/containers/0/args/-","value":"--metrics-secure=true"},
				{"op":"add","path":"/spec/template/spec/containers/0/args/-","value":"--metrics-service-monitor-enabled=false"},
				{"op":"add","path":"/spec/template/spec/containers/0/args/-","value":"--metrics-cert-path=%s"},
				{"op":"add","path":"/spec/template/spec/containers/0/volumeMounts",
				 "value":[{"name":"metrics-certs","mountPath":"%s","readOnly":true}]},
				{"op":"add","path":"/spec/template/spec/volumes",
				 "value":[{"name":"metrics-certs","secret":{"secretName":"%s","optional":false,
				 "items":[{"key":"ca.crt","path":"ca.crt"},{"key":"tls.crt","path":"tls.crt"},
				 {"key":"tls.key","path":"tls.key"}]}}]}
			]`, metricsCertificateMountPath, metricsCertificateMountPath, metricsServerCertificateSecret)
			cmd = exec.Command("kubectl", "patch", "deployment", "hyperfleet-operator-controller-manager",
				"--namespace", namespace, "--type=json", "--patch", securePatch)
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			cmd = exec.Command("kubectl", "rollout", "status", "deployment/hyperfleet-operator-controller-manager",
				"--namespace", namespace, "--timeout=2m")
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			By("waiting for the replacement manager Pod")
			Eventually(func(g Gomega) {
				cmd = exec.Command("kubectl", "get", "pods", "-l", "control-plane=controller-manager",
					"-o", activeManagerPodsTemplate, "--namespace", namespace)
				output, getErr := utils.Run(cmd)
				g.Expect(getErr).NotTo(HaveOccurred())
				podNames := utils.GetNonEmptyLines(output)
				g.Expect(podNames).To(HaveLen(1), "expected exactly one non-terminating manager Pod")
				controllerPodName = podNames[0]
			}).Should(Succeed())

			By("verifying secure scrape, token rejection, and CA validation")
			secureMetricsURL := fmt.Sprintf("https://%s.%s.svc.cluster.local:%s/metrics",
				metricsServiceName, namespace, metricsPort)
			cmd = exec.Command("kubectl", "run", secureMetricsCurlPod, "--restart=Never", "--namespace", namespace,
				"--image="+metricsCurlImage, "--overrides", fmt.Sprintf(`{
					"spec": {
						"serviceAccount": %q,
						"containers": [{
							"name": "curl",
							"image": %q,
							"command": ["/bin/sh", "-c"],
							"args": [%q],
							"volumeMounts": [{"name": "metrics-ca", "mountPath": "/var/run/metrics", "readOnly": true}],
							"securityContext": {
								"allowPrivilegeEscalation": false,
								"capabilities": {"drop": ["ALL"]},
								"runAsNonRoot": true,
								"runAsUser": 1000,
								"seccompProfile": {"type": "RuntimeDefault"}
							}
						}],
						"volumes": [{
							"name": "metrics-ca",
							"secret": {
								"secretName": %q,
								"items": [
									{"key": "ca.crt", "path": "ca.crt"},
									{"key": "untrusted-ca.crt", "path": "untrusted-ca.crt"}
								]
							}
						}]
					}
				}`, serviceAccountName, metricsCurlImage,
					fmt.Sprintf(secureMetricsCurlCommand, secureMetricsURL), metricsServerCertificateSecret))
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			Eventually(func(g Gomega) {
				cmd = exec.Command("kubectl", "get", "pod", secureMetricsCurlPod, "--namespace", namespace,
					"-o", "jsonpath={.status.phase}")
				output, getErr := utils.Run(cmd)
				g.Expect(getErr).NotTo(HaveOccurred())
				if output == "Failed" {
					StopTrying("secure metrics curl Pod failed; inspect its logs for the scrape error").Now()
				}
				g.Expect(output).To(Equal("Succeeded"))
			}, 5*time.Minute).Should(Succeed())

			metricsOutput, err := utils.Run(exec.Command("kubectl", "logs", secureMetricsCurlPod, "--namespace", namespace))
			Expect(err).NotTo(HaveOccurred())
			Expect(metricsOutput).To(ContainSubstring("hyperfleet_operator_up"))
			Expect(metricsOutput).To(ContainSubstring("unauthenticated metrics request rejected (HTTP 401)"))
			Expect(metricsOutput).To(ContainSubstring("invalid bearer token rejected (HTTP "))
			Expect(metricsOutput).To(ContainSubstring("untrusted metrics CA rejected (curl exit 60)"))

			// A generic HTTP 500 (including a TokenReview outage) is not proof
			// of token rejection. This isolated, freshly rolled-out manager must
			// report the specific invalid-token error from the authentication layer.
			managerOutput, err := utils.Run(exec.Command("kubectl", "logs", controllerPodName,
				"--namespace", namespace, "--container", "manager"))
			Expect(err).NotTo(HaveOccurred())
			Expect(managerOutput).To(MatchRegexp(invalidBearerTokenLogPattern),
				"expected the authentication layer to reject the tampered bearer token")

			// The remaining specs in this Ordered suite must see the original
			// manager Deployment. On a failure, AfterAll tears down the entire
			// test install instead of attempting to restore a deleted Deployment.
			By("restoring the manager Deployment after the secure scrape")
			_, err = utils.Run(exec.Command("kubectl", "rollout", "undo",
				"deployment/hyperfleet-operator-controller-manager", "--namespace", namespace))
			Expect(err).NotTo(HaveOccurred(), "Failed to restore the manager Deployment")
			_, err = utils.Run(exec.Command("kubectl", "rollout", "status",
				"deployment/hyperfleet-operator-controller-manager", "--namespace", namespace, "--timeout=2m"))
			Expect(err).NotTo(HaveOccurred(), "Restored manager Deployment did not become ready")
			Eventually(func(g Gomega) {
				output, getErr := utils.Run(exec.Command("kubectl", "get", "pods",
					"-l", "control-plane=controller-manager", "-o", activeManagerPodsTemplate,
					"--namespace", namespace))
				g.Expect(getErr).NotTo(HaveOccurred())
				podNames := utils.GetNonEmptyLines(output)
				g.Expect(podNames).To(HaveLen(1), "expected exactly one restored manager Pod")
				controllerPodName = podNames[0]
			}).Should(Succeed())

			By("removing the secure scrape test resources")
			_, err = utils.Run(exec.Command("kubectl", "delete", "pod", secureMetricsCurlPod,
				"--namespace", namespace, "--ignore-not-found=true", "--wait=false"))
			Expect(err).NotTo(HaveOccurred())
			_, err = utils.Run(exec.Command("kubectl", "delete", "secret", metricsServerCertificateSecret,
				"--namespace", namespace, "--ignore-not-found=true", "--wait=false"))
			Expect(err).NotTo(HaveOccurred())
			_, err = utils.Run(exec.Command("kubectl", "delete", "clusterrolebinding", metricsReaderBinding,
				"--ignore-not-found=true", "--wait=false"))
			Expect(err).NotTo(HaveOccurred())
		})

		It("should have the RBAC the operator needs to manage operands", func() {
			By("verifying the manager can manage operands in its namespace")
			operandResources := []string{
				"deployments.apps",
				"services",
				"serviceaccounts",
				"configmaps",
				"roles.rbac.authorization.k8s.io",
				"rolebindings.rbac.authorization.k8s.io",
			}
			operandVerbs := []string{getVerb, listVerb, watchVerb, "create", "update", "patch"}
			for _, resource := range operandResources {
				for _, verb := range operandVerbs {
					Expect(managerCanI(verb, resource, namespace)).To(BeTrue(),
						"manager should be allowed to %s %s in %s", verb, resource, namespace)
				}
			}

			if kindMode {
				By("verifying the manager cannot manage operands in another namespace")
				for _, resource := range operandResources {
					for _, verb := range operandVerbs {
						Expect(managerCanI(verb, resource, "default")).To(BeFalse(),
							"manager should not be allowed to %s %s in default", verb, resource)
					}
					Expect(managerCanI("delete", resource, namespace)).To(BeFalse(),
						"manager should not be allowed to delete %s; owner-reference GC handles cleanup", resource)
				}
			}

			By("verifying cluster-scoped HyperFleetConfig access")
			for _, verb := range []string{getVerb, listVerb, watchVerb, "create", "update", "patch", deleteVerb} {
				Expect(managerCanI(verb, "hyperfleetconfigs.hyperfleet.redhat.com", "")).To(BeTrue(),
					"manager should retain cluster-scoped HyperFleetConfig %s access", verb)
			}
			Expect(managerCanISubresource("update", "hyperfleetconfigs", "status")).To(BeTrue())
			Expect(managerCanISubresource("update", "hyperfleetconfigs", "finalizers")).To(BeTrue())
		})
	})

	When("provisioning dependencies", func() {
		It("should provision a RabbitMQ before creating a HyperFleetConfig", func() {
			By("deploying a disposable RabbitMQ broker")
			cmd := exec.Command("kubectl", "apply", "-f", "test/e2e/rabbitmq.yaml", "-n", namespace)
			_, err := utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			By("waiting for RabbitMQ to accept AMQP connections")
			cmd = exec.Command("kubectl", "rollout", "status", "deployment", rabbitmqOperandName,
				"-n", namespace, "--timeout=3m")
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should provision a PostgreSQL database and the referenced Secrets before creating a HyperFleetConfig", func() {
			var err error
			postgres, err = newPostgresFixture(namespace)
			Expect(err).NotTo(HaveOccurred())
			ca := postgres.createTLSFixture([]string{
				postgresOperandName, postgresOperandName + "." + namespace + ".svc"})
			explicitUID := requiresExplicitUID()
			By("deploying a disposable PostgreSQL database")
			Expect(postgres.create(context.Background())).To(Succeed())
			var cmd *exec.Cmd
			if explicitUID {
				// OpenShift assigns a UID and fsGroup through its SCC; other clusters need explicit values.
				cmd = exec.Command("kubectl", "patch", "deployment", postgresOperandName, "-n", namespace,
					"--type=merge", "-p", `{"spec":{"template":{"spec":{"securityContext":{"runAsUser":999,"fsGroup":999}}}}}`)
				_, err = utils.Run(cmd)
				Expect(err).NotTo(HaveOccurred())
			}

			By("waiting for PostgreSQL to accept the migration connection")
			cmd = exec.Command("kubectl", "rollout", "status", "deployment", postgresOperandName,
				"-n", namespace, "--timeout=2m")
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			By("provisioning the documented Desire Store roles and schema")
			provisionDesireStore()
			By("creating the API database Secret")
			postgres.createDatabaseSecret(ca)
		})

		It("should enforce PostgreSQL ingress isolation", func() {
			Expect(postgres).NotTo(BeNil(), "PostgreSQL fixture was not provisioned; run the provisioning spec first")
			By("proving the CNI enforces PostgreSQL ingress isolation")
			explicitUID := requiresExplicitUID()
			canaryUID := ""
			if explicitUID {
				canaryUID = `"runAsUser":65534,`
			}
			canary := `{"spec":{"securityContext":{"runAsNonRoot":true,` + canaryUID +
				`"seccompProfile":{"type":"RuntimeDefault"}},"containers":[{"name":"canary",` +
				`"image":"docker.io/library/busybox:1.36","command":["sleep","3600"],` +
				`"securityContext":{"allowPrivilegeEscalation":false,"capabilities":{"drop":["ALL"]}}}]}}`
			cmd := exec.Command("kubectl", "run", "e2e-postgres-canary", "-n", namespace,
				"--image=docker.io/library/busybox:1.36", "--restart=Never", "--overrides="+canary,
				"-o", `jsonpath={.metadata.uid}`)
			uid, err := utils.Run(cmd)
			if err == nil {
				postgres.canaryUID = types.UID(strings.TrimSpace(uid))
			}
			Expect(err).NotTo(HaveOccurred())
			Expect(strings.TrimSpace(uid)).NotTo(BeEmpty())
			allowedCanary := `{"metadata":{"labels":{"app.kubernetes.io/name":"desire-store"}},"spec":` +
				`{"securityContext":{"runAsNonRoot":true,` + canaryUID +
				`"seccompProfile":{"type":"RuntimeDefault"}},"containers":[{"name":"canary",` +
				`"image":"docker.io/library/busybox:1.36","command":["sleep","3600"],` +
				`"securityContext":{"allowPrivilegeEscalation":false,"capabilities":{"drop":["ALL"]}}}]}}`
			cmd = exec.Command("kubectl", "run", "e2e-postgres-canary-allowed", "-n", namespace,
				"--image=docker.io/library/busybox:1.36", "--restart=Never", "--overrides="+allowedCanary,
				"-o", `jsonpath={.metadata.uid}`)
			uid, err = utils.Run(cmd)
			if err == nil {
				postgres.canaryAllowedUID = types.UID(strings.TrimSpace(uid))
			}
			Expect(err).NotTo(HaveOccurred())
			Expect(strings.TrimSpace(uid)).NotTo(BeEmpty())
			cmd = exec.Command("kubectl", "wait", "--for=condition=Ready", "pod/e2e-postgres-canary",
				"-n", namespace, "--timeout=2m")
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())
			cmd = exec.Command("kubectl", "wait", "--for=condition=Ready", "pod/e2e-postgres-canary-allowed",
				"-n", namespace, "--timeout=2m")
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())
			connect := func() (string, error) {
				out, err := utils.Run(exec.Command("kubectl", "exec", "e2e-postgres-canary", "-n", namespace,
					"--", "sh", "-c", `if nc -z -w 3 "$1" 5432 2>/dev/null; then echo reachable; else echo blocked; fi`,
					"sh", postgresOperandName))
				return strings.TrimSpace(out), err
			}
			connectAllowed := func() (string, error) {
				out, err := utils.Run(exec.Command("kubectl", "exec", "e2e-postgres-canary-allowed", "-n", namespace,
					"--", "sh", "-c", `if nc -z -w 3 "$1" 5432 2>/dev/null; then echo reachable; else echo blocked; fi`,
					"sh", postgresOperandName))
				return strings.TrimSpace(out), err
			}
			Eventually(connect).Should(Equal("reachable"))
			Eventually(connectAllowed).Should(Equal("reachable"))
			cmd = exec.Command("kubectl", "create", "-f", "test/e2e/postgres-network-policy.yaml", "-n", namespace,
				"-o", `jsonpath={.metadata.uid}`)
			uid, err = utils.Run(cmd)
			if err == nil {
				postgres.policyUID = types.UID(strings.TrimSpace(uid))
			}
			Expect(err).NotTo(HaveOccurred())
			Expect(strings.TrimSpace(uid)).NotTo(BeEmpty())
			Eventually(connect).Should(Equal("blocked"))
			Consistently(connect, 10*time.Second, 4*time.Second).Should(Equal("blocked"))
			Eventually(connectAllowed).Should(Equal("reachable"))
			Consistently(connectAllowed, 4*time.Second, 1*time.Second).Should(Equal("reachable"))
		})
	})

	When("deploying the HyperFleetConfig", func() {
		It("should enforce the restricted pod security policy on the operator namespace", func() {
			cmd := exec.Command("kubectl", "label", "--overwrite", "ns", namespace,
				"pod-security.kubernetes.io/enforce=restricted")
			_, err := utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should apply the HyperFleetConfig in test/e2e/hyperfleetconfig.yaml", func() {
			cmd := exec.Command("kubectl", "apply", "-f", "test/e2e/hyperfleetconfig.yaml")
			_, err := utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should create every expected API operand", func() {
			By("waiting for the controller to create the API operands")
			operands := [][2]string{
				{kindDeployment, apiOperandName},
				{"service", apiOperandName},
				{kindServiceAccount, apiOperandName},
				{kindConfigMap, apiConfigMapName},
				{"role", apiOperandName},
				{"rolebinding", apiOperandName},
			}
			for _, operand := range operands {
				resourceType, resourceName := operand[0], operand[1]
				Eventually(func(g Gomega) {
					cmd := exec.Command("kubectl", "get", resourceType, resourceName, "-n", namespace)
					_, err := utils.Run(cmd)
					g.Expect(err).NotTo(HaveOccurred(), "expected %s/%s to be created", resourceType, resourceName)
				}).Should(Succeed())
			}
		})

		It("should migrate a fresh database before the API becomes ready", func() {
			By("waiting for the API Deployment to complete its first migration and rollout")
			cmd := exec.Command("kubectl", "rollout", "status", "deployment", apiOperandName,
				"-n", namespace, "--timeout=2m")
			_, err := utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())
			apiPodName := waitForMigratedAPIPod("")

			By("restarting the API Pod so its migration runs again")
			cmd = exec.Command("kubectl", "delete", "pod", apiPodName, "-n", namespace)
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())
			waitForMigratedAPIPod(apiPodName)
		})

		It("should create every expected Sentinel operand per cloud-capi entity", func() {
			for _, resourceType := range sentinelResourceTypes {
				names := sentinelOperandNames(resourceType)
				operands := [][2]string{
					{kindDeployment, names.Deployment},
					{kindServiceAccount, names.ServiceAccount},
					{kindConfigMap, names.ConfigMap},
					{kindConfigMap, names.BrokerConfigMap},
					{kindNetworkPolicy, names.NetworkPolicy},
				}
				for _, operand := range operands {
					kind, resourceName := operand[0], operand[1]
					By(fmt.Sprintf("waiting for the %s Sentinel %s/%s to be created",
						resourceType, kind, resourceName))
					Eventually(func(g Gomega) {
						cmd := exec.Command("kubectl", "get", kind, resourceName, "-n", namespace)
						_, err := utils.Run(cmd)
						g.Expect(err).NotTo(HaveOccurred(), "expected %s/%s to be created", kind, resourceName)
					}).Should(Succeed())
				}
			}
		})
	})

	When("verifying the rendered Sentinel operands", func() {
		It("should render the expected config.yaml for each Sentinel", func() {
			// The fixture (test/e2e/hyperfleetconfig.yaml) enables API auth and no
			// TLS, so the base URL scheme is http and the auth block must be present.
			expectedBaseURL := "http://hyperfleet-api." + namespace + ".svc:8000"
			for _, resourceType := range sentinelResourceTypes {
				configMapName := sentinelOperandNames(resourceType).ConfigMap
				By(fmt.Sprintf("verifying the %s Sentinel config.yaml", resourceType))
				Eventually(func(g Gomega) {
					cmd := exec.Command("kubectl", "get", "configmap", configMapName,
						"-o", sentinelConfigJSONPath, "-n", namespace)
					output, err := utils.Run(cmd)
					g.Expect(err).NotTo(HaveOccurred())

					cfg, err := parseSentinelConfig(output)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(cfg.ResourceType).To(Equal(resourceType))
					g.Expect(cfg.Clients.HyperFleetAPI.BaseURL).To(Equal(expectedBaseURL))
					g.Expect(cfg.Clients.Broker.Topic).To(Equal(namespace + "-" + resourceType))
					g.Expect(cfg.Clients.HyperFleetAPI.Auth).NotTo(BeNil(),
						"API auth is enabled in the fixture; the auth block must be rendered")
					g.Expect(cfg.Clients.HyperFleetAPI.Auth.TokenPath).To(Equal(sentinelTokenPath))
					g.Expect(cfg.Clients.HyperFleetAPI.Auth.Scheme).To(Equal("Bearer"))
				}).Should(Succeed())
			}
		})

		It("should render each Sentinel broker.yaml without rabbitmq creds", func() {
			for _, resourceType := range sentinelResourceTypes {
				brokerConfigMap := sentinelOperandNames(resourceType).BrokerConfigMap

				By(fmt.Sprintf("verifying the %s Sentinel broker.yaml", resourceType))
				cmd := exec.Command("kubectl", "get", "configmap", brokerConfigMap,
					"-o", sentinelBrokerConfigJSONPath, "-n", namespace)
				output, err := utils.Run(cmd)
				Expect(err).NotTo(HaveOccurred(), "failed to read %s", brokerConfigMap)
				// broker configmap should not contain any url or "amqp://" string
				Expect(output).NotTo(ContainSubstring("amqp://"), "%s must not embed broker credentials", brokerConfigMap)
				cfg, err := parseSentinelBrokerConfig(output)
				Expect(err).NotTo(HaveOccurred())
				Expect(cfg.Broker.Type).To(Equal("rabbitmq"))
				Expect(cfg.Broker.RabbitMQ).NotTo(BeNil(),
					"the fixture uses RabbitMQ; the rabbitmq block must be rendered")
				Expect(cfg.Broker.RabbitMQ.URL).NotTo(BeNil(),
					"%s must render the url key: a re-added omitempty would break the "+
						"BROKER_RABBITMQ_URL env overlay",
					brokerConfigMap)
				Expect(*cfg.Broker.RabbitMQ.URL).To(BeEmpty(),
					"%s must render the url key empty so broker credentials stay in the Secret",
					brokerConfigMap)
				Expect(cfg.Broker.RabbitMQ.ExchangeType).To(Equal("topic"))
			}
		})

		It("should run each Sentinel ready against the broker without crashloops", func() {
			for _, resourceType := range sentinelResourceTypes {
				deploymentName := sentinelOperandNames(resourceType).Deployment

				By(fmt.Sprintf("waiting for the %s Sentinel rollout to complete", resourceType))
				cmd := exec.Command("kubectl", "rollout", "status", "deployment", deploymentName,
					"-n", namespace, "--timeout=3m")
				_, err := utils.Run(cmd)
				Expect(err).NotTo(HaveOccurred(), "%s Sentinel did not become ready", resourceType)

				By(fmt.Sprintf("verifying the %s Sentinel pod is ready", resourceType))
				sentinelReady := func(g Gomega) string {
					cmd := exec.Command("kubectl", "get", "pods", "-l", sentinelPodLabel(resourceType),
						"-o", sentinelReadyJSONPath, "-n", namespace)
					output, err := utils.Run(cmd)
					g.Expect(err).NotTo(HaveOccurred())
					return strings.TrimSpace(output)
				}
				Eventually(func(g Gomega) string { return sentinelReady(g) }).
					Should(Equal("True"), "the %s Sentinel pod is not ready", resourceType)
			}
		})

		It("rolls the API when its database Secret changes without rolling Sentinels", func() {
			hash := func(deployment string) string {
				GinkgoHelper()
				out, err := utils.Run(exec.Command("kubectl", "get", "deployment", deployment, "-n", namespace,
					"-o", `jsonpath={.spec.template.metadata.annotations.hyperfleet\.redhat\.com/config-hash}`))
				Expect(err).NotTo(HaveOccurred())
				return strings.TrimSpace(out)
			}
			apiHash := hash(apiOperandName)
			Expect(apiHash).NotTo(BeEmpty())
			sentinelHashes := make(map[string]string, len(sentinelResourceTypes))
			for _, resourceType := range sentinelResourceTypes {
				deployment := sentinelOperandNames(resourceType).Deployment
				sentinelHashes[deployment] = hash(deployment)
				Expect(sentinelHashes[deployment]).NotTo(BeEmpty())
			}
			_, err := utils.Run(exec.Command("kubectl", "annotate", "secret", postgresSecretName, "-n", namespace,
				"--overwrite", "e2e.hyperfleet.io/rotation=verified"))
			Expect(err).NotTo(HaveOccurred())
			Eventually(func() string { return hash(apiOperandName) }).ShouldNot(Equal(apiHash))
			_, err = utils.Run(exec.Command("kubectl", "rollout", "status", "deployment", apiOperandName,
				"-n", namespace, "--timeout=3m"))
			Expect(err).NotTo(HaveOccurred())
			for deployment, before := range sentinelHashes {
				Expect(hash(deployment)).To(Equal(before))
			}
		})
	})

	When("administering registrations", func() {
		It("restricts management-cluster registration to explicitly delegated Hub administrators",
			checkRegistrationAdministration)
		It("rejects registrations that reuse another registration's issuer or partition",
			checkRegistrationUniqueness)
	})

	// +kubebuilder:scaffold:e2e-webhooks-checks

})

func generateMetricsServingCertificate(
	dnsNames []string, caCommonName string,
) (caPEM, certPEM, keyPEM []byte, err error) {
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("generate CA key: %w", err)
	}
	now := time.Now()
	caTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: caCommonName},
		NotBefore:             now.Add(-time.Minute),
		NotAfter:              now.Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("create CA certificate: %w", err)
	}

	serverKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("generate server key: %w", err)
	}
	serverTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: dnsNames[0]},
		DNSNames:     dnsNames,
		NotBefore:    now.Add(-time.Minute),
		NotAfter:     now.Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	serverDER, err := x509.CreateCertificate(rand.Reader, serverTemplate, caTemplate, &serverKey.PublicKey, caKey)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("create server certificate: %w", err)
	}
	serverKeyDER, err := x509.MarshalECPrivateKey(serverKey)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("marshal server key: %w", err)
	}

	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}),
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: serverDER}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: serverKeyDER}), nil
}

const (
	serviceAccountsGroup = "system:serviceaccounts"
	authenticatedGroup   = "system:authenticated"
)

// managerCanI reports whether the controller manager is authorized for a resource action.
func managerCanI(verb, resource, resourceNamespace string) bool {
	args := managerCanIArgs(verb, resource)
	return managerCanIWithArgs(args, resourceNamespace)
}

// managerCanISubresource reports whether the controller manager is authorized for a subresource action.
func managerCanISubresource(verb, resource, subresource string) bool {
	args := managerCanIArgs(verb, resource)
	args = append(args, "--subresource", subresource)
	return managerCanIWithArgs(args, "")
}

// managerCanIArgs builds authorization-check arguments for the manager's
// complete ServiceAccount identity, using the current namespace at call time
// so that --namespace overrides are reflected.
func managerCanIArgs(verb, resource string) []string {
	subject := "system:serviceaccount:" + namespace + ":" + serviceAccountName
	nsGroup := serviceAccountsGroup + ":" + namespace
	return []string{
		"auth", "can-i", verb, resource,
		"--as", subject,
		asGroupFlag, serviceAccountsGroup,
		asGroupFlag, nsGroup,
		asGroupFlag, authenticatedGroup,
	}
}

// managerCanIWithArgs executes an authorization check and handles kubectl's denial exit status.
func managerCanIWithArgs(args []string, resourceNamespace string) bool {
	if resourceNamespace != "" {
		args = append(args, "-n", resourceNamespace)
	}
	// kubectl writes scope warnings to stderr while its authorization answer is
	// on stdout. CombinedOutput would turn a valid "yes" into unrecognized text.
	outputBytes, err := exec.Command("kubectl", args...).Output()
	output := string(outputBytes)
	allowed, recognized := parseCanIOutput(output)
	if recognized {
		if !allowed {
			// kubectl auth can-i exits with status 1 when authorization is denied.
			return false
		}
		Expect(err).NotTo(HaveOccurred(), "kubectl auth can-i failed: %v", args)
		return true
	}

	Expect(err).NotTo(HaveOccurred(), "kubectl auth can-i failed: %v", args)
	Fail(fmt.Sprintf("kubectl auth can-i returned unexpected output for %v: %q", args, output))
	return false
}

// parseCanIOutput recognizes the allowed and denied output forms emitted by kubectl auth can-i.
func parseCanIOutput(output string) (allowed, recognized bool) {
	switch result := strings.TrimSpace(output); {
	case result == "yes":
		return true, true
	case result == "no" || strings.HasPrefix(result, "no - "):
		return false, true
	default:
		return false, false
	}
}

// getMetricsOutput retrieves and returns the logs from the curl pod used to access the metrics endpoint.
func getMetricsOutput() string {
	By("getting the curl-metrics logs")
	cmd := exec.Command("kubectl", "logs", "curl-metrics", "-n", namespace)
	metricsOutput, err := utils.Run(cmd)
	Expect(err).NotTo(HaveOccurred(), "Failed to retrieve logs from curl pod")
	Expect(metricsOutput).To(ContainSubstring("< HTTP/1.1 200 OK"))
	return metricsOutput
}

// waitForMigratedAPIPod waits for a replacement API Pod, verifies that the
// migration init container exited successfully, and returns its name. A
// previous name forces the caller to observe a real replacement after restart.
func waitForMigratedAPIPod(previousName string) string {
	var podName string
	Eventually(func(g Gomega) {
		cmd := exec.Command("kubectl", "get", "pods",
			"-l", "app.kubernetes.io/name="+apiOperandName,
			"-o", "jsonpath={.items[0].metadata.name}", "-n", namespace)
		output, err := utils.Run(cmd)
		g.Expect(err).NotTo(HaveOccurred())
		podName = strings.TrimSpace(output)
		g.Expect(podName).NotTo(BeEmpty())
		if previousName != "" {
			g.Expect(podName).NotTo(Equal(previousName))
		}

		cmd = exec.Command("kubectl", "get", "pod", podName,
			"-o", `jsonpath={.status.initContainerStatuses[?(@.name=="db-migrate")].state.terminated.exitCode}`,
			"-n", namespace)
		output, err = utils.Run(cmd)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(strings.TrimSpace(output)).To(Equal("0"))

		cmd = exec.Command("kubectl", "get", "pod", podName,
			"-o", `jsonpath={.status.containerStatuses[?(@.name=="hyperfleet-api")].ready}`,
			"-n", namespace)
		output, err = utils.Run(cmd)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(strings.TrimSpace(output)).To(Equal("true"))
	}).Should(Succeed())

	return podName
}
