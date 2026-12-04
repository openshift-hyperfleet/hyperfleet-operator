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

// The standalone installer uses the installer's credentials, never the manager's.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/version"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	_ "k8s.io/client-go/plugin/pkg/client/auth"
	"k8s.io/client-go/tools/clientcmd"
)

const (
	fieldManager      = "hyperfleet-gateway-bootstrap"
	installerKey      = "hyperfleet.io/gateway-bootstrap"
	manifestDir       = "config/gateway-prerequisites/"
	crdKind           = "CustomResourceDefinition"
	crdResourcePlural = "customresourcedefinitions"
	classKind         = "GatewayClass"
	deployKind        = "Deployment"
	jobKind           = "Job"
	mutatingKind      = "MutatingWebhookConfiguration"
	validateKind      = "ValidatingWebhookConfiguration"
	envoyWebhook      = "envoy-gateway-topology-injector.envoy-gateway-system"
	// Controller and admission readiness can span several successful requests.
	bootstrapTimeout = 5 * time.Minute
	requestTimeout   = 15 * time.Second
)

type manifest struct{ file, sha string }

var pinned = []struct {
	name  string
	files []manifest
}{
	{"cert-manager", []manifest{
		{"cert-manager.yaml", "36dc703d4db4a5a876ca7b121788d473d28f4b4836bfb6f22fecfde049ab3884"},
	}},
	{"Authorino", []manifest{{"authorino.yaml", "ba2ca5d558cb7f7175e9ed6569b1ffcab2e24c9e2464cdf664ca4cc7916eb768"}}},
	{"Envoy Gateway", []manifest{
		{"envoy-rbac.yaml", "8614d3e62b4593f5fcce93cc91c54ad323ce4575bf9939b0d5c452da751cff41"},
		{"envoy-gateway.yaml", "471b2cdbea76e3de202f3ed2736f68c2a1625a3833cce7d58195a100fa067ff7"},
		{"gatewayclass.yaml", "dfc6f2c069ae8dcf047576b6bbc59c483ec19c4da6a01dcfb632ed5149630fd7"},
	}},
}

type object struct {
	*unstructured.Unstructured
	resource schema.GroupVersionResource
}

type provider struct {
	name    string
	objects []object
}

func main() {
	operatorManifest := flag.String("operator-manifest", "", "render a plain install manifest after bootstrap")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, bootstrapTimeout)
	defer cancel()
	if err := run(ctx, *operatorManifest); err != nil {
		fmt.Fprintf(os.Stderr, "Gateway prerequisites: %v\n", err)
		os.Exit(1)
	}
}

// readStdin reads all of stdin while observing ctx. io.ReadAll blocks until
// EOF, so the read runs in a goroutine and cancellation returns immediately;
// the process exits on cancellation, which also ends a still-blocked read.
// stdin is captured at call time so a later reassignment cannot redirect a
// read that has not started yet.
func readStdin(ctx context.Context) ([]byte, error) {
	stdin := os.Stdin
	type readResult struct {
		data []byte
		err  error
	}
	done := make(chan readResult, 1)
	go func() {
		data, err := io.ReadAll(stdin)
		done <- readResult{data: data, err: err}
	}()
	select {
	case r := <-done:
		return r.data, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func run(ctx context.Context, operatorManifest string) error {
	sets, err := loadManifests(manifestDir)
	if err != nil {
		return err
	}
	// Read the same minified kubeconfig used by make deploy without writing its credentials to disk.
	data, err := readStdin(ctx)
	if err != nil {
		return fmt.Errorf("read kubeconfig: %w", err)
	}
	kubeconfig, err := clientcmd.Load(data)
	if err != nil {
		return fmt.Errorf("parse kubeconfig from stdin: %w", err)
	}
	if kubeconfig.CurrentContext == "" {
		return errors.New("expected a minified kubeconfig with a current context on stdin")
	}
	cfg, err := clientcmd.NewDefaultClientConfig(*kubeconfig, &clientcmd.ConfigOverrides{}).ClientConfig()
	if err != nil {
		return fmt.Errorf("configure Kubernetes client: %w", err)
	}
	cfg.Timeout = requestTimeout
	disc, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		return fmt.Errorf("create Kubernetes discovery client: %w", err)
	}
	client, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return fmt.Errorf("create Kubernetes dynamic client: %w", err)
	}
	if err := checkPlatform(ctx, disc, sets); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "Checking gateway prerequisites in context %s\n", kubeconfig.CurrentContext)
	if err := install(ctx, client, sets); err != nil {
		return fmt.Errorf("install gateway prerequisites: %w", err)
	}
	if err := waitReady(ctx, client, disc, sets); err != nil {
		return fmt.Errorf("verify gateway prerequisite readiness: %w", err)
	}
	fmt.Fprintln(os.Stderr, "Gateway prerequisites are ready")
	if operatorManifest != "" {
		revision, err := prerequisiteRevision(ctx, client, sets)
		if err != nil {
			return fmt.Errorf("compute gateway prerequisite revision: %w", err)
		}
		data, err := os.ReadFile(operatorManifest)
		if err != nil {
			return err
		}
		output, err := markManagerManifest(data, revision)
		if err != nil {
			return err
		}
		_, err = os.Stdout.Write(output)
		return err
	}
	return nil
}

func loadManifests(dir string) ([]provider, error) {
	// Direct REST mappings let preflight distinguish a missing GatewayClass from
	// failed discovery while its CRD is not yet installed.
	plurals := map[string]string{
		"Namespace": "namespaces", crdKind: crdResourcePlural,
		"ServiceAccount": "serviceaccounts", "ConfigMap": "configmaps", "Service": "services",
		"ClusterRole": "clusterroles", "ClusterRoleBinding": "clusterrolebindings",
		"Role": "roles", "RoleBinding": "rolebindings",
		deployKind: "deployments", "Job": "jobs", classKind: "gatewayclasses",
		mutatingKind:                       "mutatingwebhookconfigurations",
		validateKind:                       "validatingwebhookconfigurations",
		"ValidatingAdmissionPolicy":        "validatingadmissionpolicies",
		"ValidatingAdmissionPolicyBinding": "validatingadmissionpolicybindings",
	}
	var sets []provider
	for _, pin := range pinned {
		set := provider{name: pin.name}
		for _, file := range pin.files {
			data, err := os.ReadFile(dir + file.file)
			if err != nil {
				return nil, err
			}
			if sum := fmt.Sprintf("%x", sha256.Sum256(data)); sum != file.sha {
				return nil, fmt.Errorf("SHA-256 mismatch for %s", file.file)
			}
			decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
			for {
				u := &unstructured.Unstructured{}
				err := decoder.Decode(u)
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					return nil, fmt.Errorf("decode %s: %w", file.file, err)
				}
				if len(u.Object) == 0 {
					continue
				}
				gvk := u.GroupVersionKind()
				resource, ok := plurals[gvk.Kind]
				if !ok || gvk.Version == "" || u.GetName() == "" {
					return nil, fmt.Errorf("unexpected object %s %q in %s", gvk, u.GetName(), file.file)
				}
				set.objects = append(set.objects, object{u, gvk.GroupVersion().WithResource(resource)})
			}
		}
		sets = append(sets, set)
	}
	return sets, nil
}

func checkPlatform(ctx context.Context, disc discovery.DiscoveryInterfaceWithContext, sets []provider) error {
	info, err := disc.ServerVersionWithContext(ctx)
	if err != nil {
		return fmt.Errorf("discover server version: %w", err)
	}
	actual, err := version.ParseSemantic(info.GitVersion)
	if err != nil || actual.Major() != 1 || actual.Minor() < 33 || actual.Minor() > 36 {
		return fmt.Errorf("the pinned gateway prerequisites expect Kubernetes 1.33–1.36; server reports %s", info.GitVersion)
	}
	served := map[schema.GroupVersion]*metav1.APIResourceList{}
	for _, set := range sets {
		for _, obj := range set.objects {
			if obj.GetKind() == classKind {
				continue // This API is part of the payload, not a platform prerequisite.
			}
			gv := obj.resource.GroupVersion()
			if served[gv] == nil {
				resources, err := disc.ServerResourcesForGroupVersionWithContext(ctx, gv.String())
				if err != nil {
					return fmt.Errorf("discover %s: %w", gv, err)
				}
				served[gv] = resources
			}
			if !serves(served[gv], obj.resource.Resource, obj.GetNamespace() != "") {
				return fmt.Errorf("required platform API %s is not served in the expected scope", obj.resource)
			}
		}
	}
	return nil
}

func serves(list *metav1.APIResourceList, resource string, namespaced bool) bool {
	for _, entry := range list.APIResources {
		if entry.Name == resource && entry.Namespaced == namespaced {
			return true
		}
	}
	return false
}

func (o object) api(client dynamic.Interface) dynamic.ResourceInterface {
	return client.Resource(o.resource).Namespace(o.GetNamespace())
}

func (o object) String() string {
	return o.GetKind() + " " + strings.TrimPrefix(o.GetNamespace()+"/"+o.GetName(), "/")
}

func install(ctx context.Context, client dynamic.Interface, sets []provider) error {
	var pending []object
	for _, set := range sets {
		missing, err := preflight(ctx, client, set)
		if err != nil {
			return fmt.Errorf("preflight %s: %w", set.name, err)
		}
		pending = append(pending, missing...)
	}
	for _, obj := range pending {
		if obj.GetKind() == classKind {
			if err := waitFor(ctx, "GatewayClass API", func(ctx context.Context) (bool, error) {
				return condition(ctx, client.Resource(crdResource), "gatewayclasses.gateway.networking.k8s.io", "Established")
			}); err != nil {
				return err
			}
		}
		u := obj.DeepCopy()
		annotations := u.GetAnnotations()
		if annotations == nil {
			annotations = make(map[string]string)
		}
		annotations[installerKey] = fieldManager
		u.SetAnnotations(annotations)
		// POST is create-only even if another installer wins the race after our GET.
		// It also avoids the last-applied annotation on the large Envoy CRDs.
		if _, err := obj.api(client).Create(ctx, u, metav1.CreateOptions{FieldManager: fieldManager}); err != nil {
			return fmt.Errorf("create %s (safe to retry; existing objects were not modified): %w", obj, err)
		}
		fmt.Fprintf(os.Stderr, "Created %s\n", obj)
	}
	return nil
}

func preflight(ctx context.Context, client dynamic.Interface, set provider) ([]object, error) {
	var missing []object
	foreign := false
	envoyHasCA := false
	for _, obj := range set.objects {
		live, err := obj.api(client).Get(ctx, obj.GetName(), metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			missing = append(missing, obj)
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", obj, err)
		}
		if live.GetDeletionTimestamp() != nil {
			return nil, fmt.Errorf("%s is being deleted", obj)
		}
		if field := difference(obj, live); field != "" {
			return nil, fmt.Errorf("existing %s differs from the pin at %s; leaving it unchanged", obj, field)
		}
		// A precreated namespace alone does not constitute a foreign install.
		if obj.GetKind() != "Namespace" && live.GetAnnotations()[installerKey] != fieldManager {
			foreign = true
		}
		if obj.GetName() == envoyWebhook {
			envoyHasCA = webhookHasCA(live)
		}
	}
	// The Envoy cert-generation Job expires after completion. Do not rerun it
	// against a working installation or mistake its absence for a partial set.
	if envoyHasCA {
		missing = slices.DeleteFunc(missing, func(obj object) bool { return obj.GetKind() == "Job" })
	}
	if foreign && len(missing) > 0 {
		return nil, fmt.Errorf("partial existing installation (missing %s); use its original installer", missing[0])
	}
	return missing, nil
}
