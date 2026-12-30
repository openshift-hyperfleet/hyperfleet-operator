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
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	_ "k8s.io/client-go/plugin/pkg/client/auth"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextensionsclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset/typed/apiextensions/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/discovery"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/certwatcher"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	hyperfleetv1alpha1 "github.com/openshift-hyperfleet/hyperfleet-operator/api/v1alpha1"
	"github.com/openshift-hyperfleet/hyperfleet-operator/internal/component/api"
	"github.com/openshift-hyperfleet/hyperfleet-operator/internal/component/desirestore"
	"github.com/openshift-hyperfleet/hyperfleet-operator/internal/component/sentinel"
	"github.com/openshift-hyperfleet/hyperfleet-operator/internal/controller"
	"github.com/openshift-hyperfleet/hyperfleet-operator/internal/metrics"
	"github.com/openshift-hyperfleet/hyperfleet-operator/internal/registrationpolicy"
	"github.com/openshift-hyperfleet/hyperfleet-operator/internal/servicemonitor"
	// +kubebuilder:scaffold:imports
)

var gcpProjectIDRegexp = regexp.MustCompile(`^[a-z][a-z0-9-]{4,28}[a-z0-9]$`)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	utilruntime.Must(apiextensionsv1.AddToScheme(scheme))
	utilruntime.Must(hyperfleetv1alpha1.AddToScheme(scheme))
	// +kubebuilder:scaffold:scheme
}

// nolint:gocyclo
func main() {
	var metricsAddr string
	var metricsCertPath, metricsCertName, metricsCertKey string
	var webhookCertPath, webhookCertName, webhookCertKey string
	var enableLeaderElection bool
	var probeAddr string
	var secureMetrics bool
	var serviceMonitorEnabled bool
	var metricsServiceMonitorCASecretName, metricsServiceMonitorCASecretKey string
	var metricsServiceMonitorServerName string
	var metricsServiceMonitorAuthorizationSecretName, metricsServiceMonitorAuthorizationSecretKey string
	var enableHTTP2 bool
	var tlsOpts []func(*tls.Config)
	// Defaults follow the HyperFleet health-endpoints / metrics standards, matching
	// the API, Sentinel and Adapter components: metrics on :9090 over plain HTTP at
	// /metrics, health/readiness on :8080. Set 0 on metrics-bind-address to disable.
	flag.StringVar(&metricsAddr, "metrics-bind-address", ":9090", "The address the metrics endpoint binds to. "+
		"Defaults to :9090 (HyperFleet standard). Set to 0 to disable the metrics service.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8080", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flag.BoolVar(&secureMetrics, "metrics-secure", false,
		"If set, the metrics endpoint is served securely via HTTPS with authn/authz. "+
			"The HyperFleet standard scrapes plain HTTP, so this defaults to false.")
	flag.BoolVar(&serviceMonitorEnabled, "metrics-service-monitor-enabled", true,
		"Create and maintain the operator ServiceMonitor when the Prometheus Operator API is available. "+
			"Disable when a GitOps-managed ServiceMonitor owns that object instead.")
	flag.StringVar(&metricsServiceMonitorCASecretName, "metrics-service-monitor-ca-secret-name", "",
		"Name of the Secret containing the CA used to verify secure metrics scraping.")
	flag.StringVar(&metricsServiceMonitorCASecretKey, "metrics-service-monitor-ca-secret-key", "",
		"Key in --metrics-service-monitor-ca-secret-name containing the CA certificate.")
	flag.StringVar(&metricsServiceMonitorServerName, "metrics-service-monitor-server-name", "",
		"Expected TLS server name for secure metrics scraping.")
	flag.StringVar(&metricsServiceMonitorAuthorizationSecretName, "metrics-service-monitor-authorization-secret-name", "",
		"Name of the Secret containing a bearer credential authorized to scrape secure metrics.")
	flag.StringVar(&metricsServiceMonitorAuthorizationSecretKey, "metrics-service-monitor-authorization-secret-key", "",
		"Key in --metrics-service-monitor-authorization-secret-name containing the bearer credential.")
	flag.StringVar(&webhookCertPath, "webhook-cert-path", "", "The directory that contains the webhook certificate.")
	flag.StringVar(&webhookCertName, "webhook-cert-name", "tls.crt", "The name of the webhook certificate file.")
	flag.StringVar(&webhookCertKey, "webhook-cert-key", "tls.key", "The name of the webhook key file.")
	flag.StringVar(&metricsCertPath, "metrics-cert-path", "",
		"The directory that contains the metrics server certificate.")
	flag.StringVar(&metricsCertName, "metrics-cert-name", "tls.crt", "The name of the metrics server certificate file.")
	flag.StringVar(&metricsCertKey, "metrics-cert-key", "tls.key", "The name of the metrics server key file.")
	flag.BoolVar(&enableHTTP2, "enable-http2", false,
		"If set, HTTP/2 will be enabled for the metrics and webhook servers")
	opts := zap.Options{
		Development: true,
	}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	// Publish the build-info and up metrics into controller-runtime's registry so
	// they are exposed on the same /metrics endpoint as the reconcile metrics.
	metrics.Init()

	// if the enable-http2 flag is false (the default), http/2 should be disabled
	// due to its vulnerabilities. More specifically, disabling http/2 will
	// prevent from being vulnerable to the HTTP/2 Stream Cancellation and
	// Rapid Reset CVEs. For more information see:
	// - https://github.com/advisories/GHSA-qppj-fm5r-hxr3
	// - https://github.com/advisories/GHSA-4374-p667-p6c8
	disableHTTP2 := func(c *tls.Config) {
		setupLog.Info("disabling http/2")
		c.NextProtos = []string{"http/1.1"}
	}

	if !enableHTTP2 {
		tlsOpts = append(tlsOpts, disableHTTP2)
	}

	// Create watchers for metrics and webhooks certificates
	var metricsCertWatcher, webhookCertWatcher *certwatcher.CertWatcher

	// Initial webhook TLS options
	webhookTLSOpts := tlsOpts

	if len(webhookCertPath) > 0 {
		setupLog.Info("Initializing webhook certificate watcher using provided certificates",
			"webhook-cert-path", webhookCertPath, "webhook-cert-name", webhookCertName, "webhook-cert-key", webhookCertKey)

		var err error
		webhookCertWatcher, err = certwatcher.New(
			filepath.Join(webhookCertPath, webhookCertName),
			filepath.Join(webhookCertPath, webhookCertKey),
		)
		if err != nil {
			setupLog.Error(err, "Failed to initialize webhook certificate watcher")
			os.Exit(1)
		}

		webhookTLSOpts = append(webhookTLSOpts, func(config *tls.Config) {
			config.GetCertificate = webhookCertWatcher.GetCertificate
		})
	}

	webhookServer := webhook.NewServer(webhook.Options{
		TLSOpts: webhookTLSOpts,
	})

	// Metrics endpoint is enabled in 'config/default/kustomization.yaml'. The Metrics options configure the server.
	// More info:
	// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.21.0/pkg/metrics/server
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
		// https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.21.0/pkg/metrics/filters#WithAuthenticationAndAuthorization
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

		var err error
		metricsCertWatcher, err = certwatcher.New(
			filepath.Join(metricsCertPath, metricsCertName),
			filepath.Join(metricsCertPath, metricsCertKey),
		)
		if err != nil {
			setupLog.Error(err, "to initialize metrics certificate watcher", "error", err)
			os.Exit(1)
		}

		metricsServerOptions.TLSOpts = append(metricsServerOptions.TLSOpts, func(config *tls.Config) {
			config.GetCertificate = metricsCertWatcher.GetCertificate
		})
	}

	// operatorNamespace is where all operands are created. It comes from the
	// downward API (OPERATOR_NAMESPACE) in-cluster; the fallback keeps `make run`
	// and local development working when the env var is absent. The fallback must
	// match the deploy namespace in config/default/kustomization.yaml. Computed
	// before NewManager because it also scopes the Secret cache below.
	operatorNamespace := os.Getenv("OPERATOR_NAMESPACE")
	if operatorNamespace == "" {
		operatorNamespace = "hyperfleet-system"
		setupLog.Info("OPERATOR_NAMESPACE not set; falling back to default operator namespace",
			"namespace", operatorNamespace)
	}

	cfg := ctrl.GetConfigOrDie()
	gatewayWatches, err := discoverGatewayWatches(cfg)
	if err != nil {
		setupLog.Error(err, "unable to check gateway watch APIs")
		os.Exit(1)
	}
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsServerOptions,
		WebhookServer:          webhookServer,
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "85932bfd.redhat.com",
		// Every referenced Secret and every rendered operand lives in the operator's
		// own namespace (see SecretReference and bundle components), so these
		// informers must not list or watch the same resource types cluster-wide.
		// This cache scope is intentionally kept in lockstep with the namespaced
		// operand RBAC markers in internal/controller/hyperfleetconfig_controller.go.
		// The registration policy informers watch only their named objects, in
		// lockstep with the name-limited RBAC markers in
		// internal/registrationpolicy/controller.go.
		Cache: cache.Options{
			ByObject: cacheByObject(operatorNamespace, gatewayWatches...),
		},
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
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	// RELATED_IMAGE_HYPERFLEET_API should be digest-pinned in production; OLM pins
	// it at bundle-build time via the relatedImages convention. Warn — but do not
	// fail — when it is unset or uses a mutable tag, so `make run` and tag-based
	// deploys keep working while the risk is surfaced in the logs.
	apiImage := os.Getenv(api.RelatedImageEnv)
	switch {
	case apiImage == "":
		setupLog.Info("RELATED_IMAGE_HYPERFLEET_API not set; falling back to the " +
			"compiled-in default API image (not recommended for production)")
	case !strings.Contains(apiImage, "@sha256:"):
		setupLog.Info("RELATED_IMAGE_HYPERFLEET_API is not digest-pinned; pin the API image by digest for production",
			"image", apiImage)
	}

	// ---
	// Start of SENTINEL required env variables
	// ---
	// RELATED_IMAGE_HYPERFLEET_SENTINEL is required (Sentinel has no compiled-in
	// default image). It should be digest-pinned in production; OLM pins it at
	// bundle-build time via the relatedImages convention. A mutable tag only
	// produces a warning, so tag-based deploys keep working.
	sentinelImage := os.Getenv(sentinel.RelatedImageEnv)
	switch {
	case sentinelImage == "":
		setupLog.Error(nil, "RELATED_IMAGE_HYPERFLEET_SENTINEL not set")
		os.Exit(1)
	case !strings.Contains(sentinelImage, "@sha256:"):
		setupLog.Info("RELATED_IMAGE_HYPERFLEET_SENTINEL is not digest-pinned; "+
			"pin the Sentinel image by digest for production", "image", sentinelImage)
	}

	desireStoreImage := os.Getenv(desirestore.RelatedImageEnv)
	if desireStoreImage != "" && !strings.Contains(desireStoreImage, "@sha256:") {
		setupLog.Info("RELATED_IMAGE_HYPERFLEET_DESIRE_STORE is not digest-pinned", "image", desireStoreImage)
	}

	// Create BrokerInfo struct to pass to the reconciler.
	brokerInfo, err := envToBrokerInfo()
	if err != nil {
		setupLog.Error(nil, err.Error())
		os.Exit(1)
	}

	gatewayAuthorinoImage := os.Getenv("RELATED_IMAGE_HYPERFLEET_GATEWAY_AUTHORINO")
	gatewayEnvoyImage := os.Getenv("RELATED_IMAGE_HYPERFLEET_GATEWAY_ENVOY")
	if os.Getenv("HYPERFLEET_GATEWAY_ALLOW_UNPINNED_IMAGES") != "true" {
		if err := controller.ValidateGatewayImageOverrides(gatewayAuthorinoImage, gatewayEnvoyImage); err != nil {
			setupLog.Error(err, "invalid gateway image override")
			os.Exit(1)
		}
	}

	if err := (&controller.HyperFleetConfigReconciler{
		Client:                mgr.GetClient(),
		APIReader:             mgr.GetAPIReader(),
		Scheme:                mgr.GetScheme(),
		OperatorNamespace:     operatorNamespace,
		APIImage:              apiImage,
		SentinelImage:         sentinelImage,
		DesireStoreImage:      desireStoreImage,
		BrokerInfo:            brokerInfo,
		GatewayWatchTypes:     gatewayWatches,
		GatewayAuthorinoImage: gatewayAuthorinoImage,
		GatewayEnvoyImage:     gatewayEnvoyImage,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "HyperFleetConfig")
		os.Exit(1)
	}
	if err := (&registrationpolicy.Reconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "registration-admission-policy")
		os.Exit(1)
	}
	// +kubebuilder:scaffold:builder

	// Create the operator's own ServiceMonitor at runtime, but only when the
	// Prometheus Operator API is present. Shipping it in the OLM bundle would fail
	// the InstallPlan on clusters without the monitoring.coreos.com CRD and block
	// the operator install; this bootstrapper degrades gracefully instead. See the
	// servicemonitor package doc for the full rationale.
	//
	// Skipped entirely when metrics are disabled (metricsAddr == "0", the same
	// sentinel controller-runtime's metrics server itself checks — see
	// metricsserver.NewServer): the ServiceMonitor always points at the metrics
	// Service's "metrics" port, so with no metrics server listening it would only
	// give Prometheus a target that fails every scrape.
	if metricsAddr != "0" && serviceMonitorEnabled {
		scrapeConfig := servicemonitor.ScrapeConfig{
			Secure:                       secureMetrics,
			ServingCertificateConfigured: metricsCertPath != "",
			TLSCASecretName:              metricsServiceMonitorCASecretName,
			TLSCASecretKey:               metricsServiceMonitorCASecretKey,
			ServerName:                   metricsServiceMonitorServerName,
			AuthorizationSecretName:      metricsServiceMonitorAuthorizationSecretName,
			AuthorizationSecretKey:       metricsServiceMonitorAuthorizationSecretKey,
		}
		if err := scrapeConfig.Validate(); err != nil {
			setupLog.Error(err, "invalid ServiceMonitor scrape configuration")
			os.Exit(1)
		}
		if err := mgr.Add(&servicemonitor.Bootstrapper{
			Config:       mgr.GetConfig(),
			Namespace:    operatorNamespace,
			ScrapeConfig: scrapeConfig,
		}); err != nil {
			setupLog.Error(err, "unable to add ServiceMonitor bootstrapper")
			os.Exit(1)
		}
	} else if metricsAddr == "0" {
		setupLog.Info("metrics disabled (metrics-bind-address=0); skipping ServiceMonitor bootstrap")
	} else {
		setupLog.Info("ServiceMonitor bootstrap disabled; an external GitOps configuration owns metrics scraping")
	}

	if metricsCertWatcher != nil {
		setupLog.Info("Adding metrics certificate watcher to manager")
		if err := mgr.Add(metricsCertWatcher); err != nil {
			setupLog.Error(err, "unable to add metrics certificate watcher to manager")
			os.Exit(1)
		}
	}

	if webhookCertWatcher != nil {
		setupLog.Info("Adding webhook certificate watcher to manager")
		if err := mgr.Add(webhookCertWatcher); err != nil {
			setupLog.Error(err, "unable to add webhook certificate watcher to manager")
			os.Exit(1)
		}
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	setupLog.Info("starting manager")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}

func discoverGatewayWatches(cfg *rest.Config) ([]client.Object, error) {
	const (
		requestTimeout  = 5 * time.Second
		discoveryBudget = 20 * time.Second
	)
	probe := rest.CopyConfig(cfg)
	probe.Timeout = requestTimeout
	disc, err := discovery.NewDiscoveryClientForConfig(probe)
	if err != nil {
		return nil, err
	}
	crds, err := apiextensionsclient.NewForConfig(probe)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), discoveryBudget)
	defer cancel()
	objects, missing, err := controller.DiscoverGatewayWatches(ctx, disc, crds.CustomResourceDefinitions())
	if err != nil {
		return nil, err
	}
	if len(missing) > 0 {
		setupLog.Info("Gateway watches disabled; install gateway prerequisites and restart the manager to enable them",
			"missing_apis", missing)
	} else {
		setupLog.Info("Gateway APIs available; registering namespaced watches", "count", len(objects))
	}
	return objects, nil
}

// cacheByObject scopes the namespaced operand informers to the operator
// namespace and the registration policy informers to their named objects.
func cacheByObject(operatorNamespace string, gatewayTypes ...client.Object) map[client.Object]cache.ByObject {
	byObject := namespacedCacheByObject(operatorNamespace, gatewayTypes...)
	maps.Copy(byObject, registrationpolicy.CacheByObject())
	return byObject
}

func namespacedCacheByObject(operatorNamespace string, gatewayTypes ...client.Object) map[client.Object]cache.ByObject {
	byObject := map[client.Object]cache.ByObject{
		&corev1.Secret{}: {Namespaces: map[string]cache.Config{operatorNamespace: {}}},
	}
	for _, operandType := range controller.NamespacedOperandTypes(gatewayTypes...) {
		byObject[operandType] = cache.ByObject{
			Namespaces: map[string]cache.Config{operatorNamespace: {}},
		}
	}
	return byObject
}

// envToBrokerInfo will extract BROKER_TYPE and BROKER_GOOGLEPUBSUB_PROJECT_ID into
// BrokerInfo struct to use for the sentinel component
func envToBrokerInfo() (*sentinel.BrokerInfo, error) {
	brokerInfo := &sentinel.BrokerInfo{}
	// Will fail if BROKER_TYPE is not set to a valid value
	// we log the error and exit.
	brokerType := sentinel.BrokerType(os.Getenv(sentinel.BrokerTypeEnv))
	if brokerType == "" {
		brokerType = sentinel.DefaultBrokerType
	} else if brokerType != sentinel.BrokerTypeRabbitMQ && brokerType != sentinel.BrokerTypeGooglePubSub {
		err := fmt.Errorf("BROKER_TYPE must be set to either 'rabbitmq' or 'googlepubsub'")
		return nil, err
	}
	// brokerType is set to "rabbitmq" or "googlepubsub" at this point
	brokerInfo.Type = brokerType

	if brokerType == sentinel.BrokerTypeGooglePubSub {
		brokerProjectID := os.Getenv(sentinel.BrokerGooglePubSubProjectIDEnv)
		// verify that it is not empty
		if brokerProjectID == "" {
			err := fmt.Errorf("BROKER_GOOGLEPUBSUB_PROJECT_ID must be set and non-empty if broker type is 'googlepubsub'")
			return nil, err
		}
		// GCP project IDs: 6-30 lowercase letters, digits and hyphens;
		// must start with a letter and must not end with a hyphen.
		if !gcpProjectIDRegexp.MatchString(brokerProjectID) {
			err := fmt.Errorf("BROKER_GOOGLEPUBSUB_PROJECT_ID: %q is not a valid GCP project ID", brokerProjectID)
			return nil, err
		}
		brokerInfo.ProjectID = brokerProjectID
	}
	return brokerInfo, nil
}
