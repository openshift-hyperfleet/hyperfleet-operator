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

package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	hyperfleetv1alpha1 "github.com/openshift-hyperfleet/hyperfleet-operator/api/v1alpha1"
	// +kubebuilder:scaffold:imports
)

// These tests use Ginkgo (BDD-style Go testing framework). Refer to
// http://onsi.github.io/ginkgo/ to learn more about Ginkgo.

var (
	ctx       context.Context
	cancel    context.CancelFunc
	testEnv   *envtest.Environment
	cfg       *rest.Config
	k8sClient client.Client
)

func TestControllers(t *testing.T) {
	RegisterFailHandler(Fail)

	RunSpecs(t, "Controller Suite")
}

var _ = BeforeSuite(func() {
	logf.SetLogger(zap.New(zap.WriteTo(GinkgoWriter), zap.UseDevMode(true)))

	ctx, cancel = context.WithCancel(context.TODO())

	var err error
	err = hyperfleetv1alpha1.AddToScheme(scheme.Scheme)
	Expect(err).NotTo(HaveOccurred())

	// +kubebuilder:scaffold:scheme

	By("booting test environment")
	crdDirs := make([]string, 0, 2)
	crdDirs = append(crdDirs, filepath.Join("..", "..", "config", "crd", "bases"))
	// The vendored gateway prerequisite manifests carry the CRDs the gateway
	// prune paths exercise; extract them so envtest serves those APIs.
	gatewayCRDs, err := extractGatewayCRDs()
	Expect(err).NotTo(HaveOccurred())
	crdDirs = append(crdDirs, gatewayCRDs)
	testEnv = &envtest.Environment{
		CRDDirectoryPaths:     crdDirs,
		ErrorIfCRDPathMissing: true,
	}

	// Retrieve the first found binary directory to allow running tests from IDEs
	if getFirstFoundEnvTestBinaryDir() != "" {
		testEnv.BinaryAssetsDirectory = getFirstFoundEnvTestBinaryDir()
	}

	// cfg is defined in this file globally.
	cfg, err = testEnv.Start()
	Expect(err).NotTo(HaveOccurred())
	Expect(cfg).NotTo(BeNil())

	k8sClient, err = client.New(cfg, client.Options{Scheme: scheme.Scheme})
	Expect(err).NotTo(HaveOccurred())
	Expect(k8sClient).NotTo(BeNil())
})

var _ = AfterSuite(func() {
	By("tearing down the test environment")
	cancel()
	err := testEnv.Stop()
	Expect(err).NotTo(HaveOccurred())
})

// extractGatewayCRDs writes every CustomResourceDefinition document from the
// vendored gateway prerequisite manifests into a temporary directory, one CRD
// per file, so envtest can serve the gateway APIs.
func extractGatewayCRDs() (string, error) {
	dir, err := os.MkdirTemp("", "gateway-crds")
	if err != nil {
		return "", err
	}
	for _, manifest := range []string{"envoy-gateway.yaml", "authorino.yaml", "cert-manager.yaml"} {
		data, err := os.ReadFile(filepath.Join("..", "..", "config", "gateway-prerequisites", manifest))
		if err != nil {
			return "", err
		}
		decoder := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
		for {
			var doc map[string]any
			if err := decoder.Decode(&doc); err != nil {
				if errors.Is(err, io.EOF) {
					break
				}
				return "", err
			}
			if doc == nil || doc["kind"] != "CustomResourceDefinition" {
				continue
			}
			name, _ := doc["metadata"].(map[string]any)["name"].(string)
			if name == "" {
				continue
			}
			out, err := json.Marshal(doc)
			if err != nil {
				return "", err
			}
			if err := os.WriteFile(filepath.Join(dir, name+".json"), out, 0o600); err != nil {
				return "", err
			}
		}
	}
	return dir, nil
}

// deleteSingletonAndWait removes the "cluster" singleton and blocks until the
// API server confirms it is gone, so each spec starts from a clean slate. Specs
// schedule it via DeferCleanup immediately after a successful Create (both the
// CRD-validation and the reconciler specs force the same singleton name, so they
// would otherwise collide); the negative specs never create and so never
// schedule it. The cleanup is still idempotent by design: NotFound on delete is
// a valid "already clean" outcome, while any other delete error fails the
// calling spec loudly rather than being masked as an Eventually timeout below.
// GinkgoHelper attributes any failure here to the spec that scheduled it.
func deleteSingletonAndWait(ctx context.Context) {
	GinkgoHelper()
	obj := &hyperfleetv1alpha1.HyperFleetConfig{
		ObjectMeta: metav1.ObjectMeta{Name: hyperfleetv1alpha1.SingletonName},
	}
	if err := k8sClient.Delete(ctx, obj); err != nil && !apierrors.IsNotFound(err) {
		Expect(err).NotTo(HaveOccurred())
	}
	Eventually(func() bool {
		err := k8sClient.Get(ctx,
			types.NamespacedName{Name: hyperfleetv1alpha1.SingletonName},
			&hyperfleetv1alpha1.HyperFleetConfig{})
		return apierrors.IsNotFound(err)
	}).Should(BeTrue())
}

// getFirstFoundEnvTestBinaryDir locates the first binary in the specified path.
// ENVTEST-based tests depend on specific binaries, usually located in paths set by
// controller-runtime. When running tests directly (e.g., via an IDE) without using
// Makefile targets, the 'BinaryAssetsDirectory' must be explicitly configured.
//
// This function streamlines the process by finding the required binaries, similar to
// setting the 'KUBEBUILDER_ASSETS' environment variable. To ensure the binaries are
// properly set up, run 'make setup-envtest' beforehand.
func getFirstFoundEnvTestBinaryDir() string {
	basePath := filepath.Join("..", "..", "bin", "k8s")
	entries, err := os.ReadDir(basePath)
	if err != nil {
		logf.Log.Error(err, "Failed to read directory", "path", basePath)
		return ""
	}
	for _, entry := range entries {
		if entry.IsDir() {
			return filepath.Join(basePath, entry.Name())
		}
	}
	return ""
}
