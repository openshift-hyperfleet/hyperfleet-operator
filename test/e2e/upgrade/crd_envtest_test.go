// Copyright 2026. Licensed under the Apache License, Version 2.0.

package upgrade

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"
)

// Exercise actual CRD watch history, instance endpoints and UID-preconditioned
// cleanup. envtest supplies an API server; it does not run OLM.
func TestCRDTransitionOnAPIServer(t *testing.T) {
	assets := os.Getenv("KUBEBUILDER_ASSETS")
	if assets == "" {
		t.Skip("requires envtest assets; run make test")
	}
	configDir := filepath.Join("..", "..", "..", "config")
	bases := filepath.Join(configDir, "crd", "bases")
	env := &envtest.Environment{BinaryAssetsDirectory: assets, UseExistingCluster: ptr.To(false),
		CRDDirectoryPaths:     []string{filepath.Join(bases, "hyperfleet.redhat.com_hyperfleetconfigs.yaml")},
		ErrorIfCRDPathMissing: true}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Error(err)
		}
	})
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	client, err := dynamic.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	h := fakeHarness(t)
	h.clients.dynamic, h.clients.watches = client, client
	h.config.Timeout = 10 * time.Second
	ctx := t.Context()
	createSample := func(resource dynamic.ResourceInterface, file string) *unstructured.Unstructured {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(configDir, "samples", file))
		if err != nil {
			t.Fatal(err)
		}
		obj := &unstructured.Unstructured{}
		if err = yaml.Unmarshal(data, &obj.Object); err != nil {
			t.Fatal(err)
		}
		created, err := resource.Create(ctx, obj, metav1.CreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return created
	}
	configs, crds := client.Resource(hfcResource), client.Resource(crdResource)
	original := createSample(configs, "hyperfleet_v1alpha1_hyperfleetconfig.yaml")
	h.state.HFCUID = original.GetUID()
	hfc, err := crds.Get(ctx, hfcCRD, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	checkpoint, err := absentCheckpoint(ctx, crds, registrationCRD)
	if err != nil {
		t.Fatal(err)
	}
	_, err = envtest.InstallCRDs(cfg, envtest.CRDInstallOptions{ErrorIfPathMissing: true,
		Paths: []string{filepath.Join(bases, "hyperfleet.redhat.com_managementclusterregistrations.yaml")}})
	if err != nil {
		t.Fatal(err)
	}
	registration, err := crds.Get(ctx, registrationCRD, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err = h.verifyCreationHistory(ctx, crds, registration, checkpoint); err != nil {
		t.Fatal("could not replay the original cluster-scoped CRD creation", err)
	}
	h.state.CRDs = map[string]crdReceipt{hfcCRD: {UID: hfc.GetUID()}, registrationCRD: {UID: registration.GetUID()}}
	current, err := configs.Get(ctx, hfcName, metav1.GetOptions{})
	if err != nil || current.GetUID() != original.GetUID() {
		t.Fatal("adding the registration CRD lost the baseline singleton", err)
	}
	records := client.Resource(crdInstances[registrationCRD])
	record := createSample(records, "hyperfleet_v1alpha1_managementclusterregistration.yaml")
	if err = h.cleanupCRD(ctx, registrationCRD); err == nil {
		t.Fatal("cleanup accepted a live registration")
	}
	if err = records.Delete(ctx, record.GetName(), metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err = h.cleanupHFC(ctx); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{hfcCRD, registrationCRD} {
		if err = h.cleanupCRD(ctx, name); err != nil {
			t.Fatal(err)
		}
		if _, err = crds.Get(ctx, name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			t.Fatalf("expected CRD %s to be gone: %v", name, err)
		}
	}
}
