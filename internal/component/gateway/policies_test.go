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

// The expected values are the public fields of the CRDs and proxy config.
//
//nolint:goconst
package gateway_test

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	. "github.com/onsi/gomega"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	hyperfleetv1alpha1 "github.com/openshift-hyperfleet/hyperfleet-operator/api/v1alpha1"
	"github.com/openshift-hyperfleet/hyperfleet-operator/internal/component/gateway"
)

func TestRenderAccessPolicies(t *testing.T) {
	g := NewWithT(t)
	policies := gateway.RenderAccessPolicies("cluster", testNamespace)
	g.Expect(policies).To(Equal(gateway.RenderAccessPolicies("cluster", testNamespace)))
	g.Expect(policies).To(HaveLen(3))
	for _, policy := range policies {
		u := policy.(*unstructured.Unstructured)
		refs, _, err := unstructured.NestedSlice(u.Object, "spec", "targetRefs")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(refs).To(Equal([]any{map[string]any{
			"group": "gateway.networking.k8s.io", "kind": "Gateway", "name": "hyperfleet-gateway", "sectionName": "https",
		}}))
	}
	u := policies[0].(*unstructured.Unstructured)
	removed, _, err := unstructured.NestedStringSlice(u.Object, "spec", "headers", "earlyRequestHeaders", "remove")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(removed).To(ConsistOf("x-hyperfleet-identity", "x-hyperfleet-system", "x-tenant-tenancy-ocid",
		"x-tenant-compartment", "x-tenant-org", "x-tenant-project", "x-wristband"))
	u = policies[1].(*unstructured.Unstructured)
	open, found, err := unstructured.NestedBool(u.Object, "spec", "extAuth", "failOpen")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(found).To(BeTrue())
	g.Expect(open).To(BeFalse())
	u = policies[2].(*unstructured.Unstructured)
	lua, _, err := unstructured.NestedSlice(u.Object, "spec", "lua")
	g.Expect(err).NotTo(HaveOccurred())
	program := lua[0].(map[string]any)["inline"]
	g.Expect(program).To(ContainSubstring(`dynamicMetadata():get("envoy.filters.http.ext_authz")`))
	g.Expect(program).To(ContainSubstring(`type(token) ~= "string" or token == ""`))
	g.Expect(program).To(ContainSubstring(`{[":status"] = "403"}`))
	g.Expect(program).To(ContainSubstring(`replace("authorization", "Bearer " .. token)`))
	g.Expect(program).NotTo(ContainSubstring(`headers():get`))
}

func TestRenderGeneralAuthConfig(t *testing.T) {
	g := NewWithT(t)
	cr := newCR("", hyperfleetv1alpha1.IdentityProvider{Issuer: issuerA})
	cr.Spec.Bundle = hyperfleetv1alpha1.BundleCloudCAPI
	const public = "gateway.example.com"
	plain, err := gateway.RenderGeneralAuthConfig(cr, testNamespace, "", nil)
	g.Expect(err).NotTo(HaveOccurred())
	withPublic, err := gateway.RenderGeneralAuthConfig(cr, testNamespace, public, nil)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(withPublic.GetLabels()).To(HaveKeyWithValue("hyperfleet.io/gateway", "general"))
	internal, _, err := unstructured.NestedStringSlice(plain.Object, "spec", "hosts")
	g.Expect(err).NotTo(HaveOccurred())
	hosts, _, err := unstructured.NestedStringSlice(withPublic.Object, "spec", "hosts")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(hosts).To(Equal(append(internal, public)))
	unstructured.RemoveNestedField(plain.Object, "spec", "hosts")
	unstructured.RemoveNestedField(withPublic.Object, "spec", "hosts")
	g.Expect(withPublic).To(Equal(plain), "additional host must not change authorization or wristband settings")
	invalid := []string{
		"*.example.com", "gateway", "gateway.example.com:443", "https://gateway.example.com", "192.0.2.1",
		// A label over the 63-character DNS limit passes the subdomain check
		// but must be rejected like the CRD's admission pattern rejects it.
		strings.Repeat("a", 64) + ".example.com",
	}
	for _, hostname := range invalid {
		_, err := gateway.RenderGeneralAuthConfig(cr, testNamespace, hostname, nil)
		g.Expect(err).To(HaveOccurred(), hostname)
	}
}

func TestAccessPoliciesAgainstPinnedEnvoyCRDs(t *testing.T) {
	assets := os.Getenv("KUBEBUILDER_ASSETS")
	if assets == "" {
		t.Skip("requires envtest assets; use make test")
	}
	g := NewWithT(t)
	path := filepath.Join("..", "..", "..", "config", "gateway-prerequisites", "envoy-gateway.yaml")
	f, err := os.Open(path)
	g.Expect(err).NotTo(HaveOccurred())
	t.Cleanup(func() { g.Expect(f.Close()).To(Succeed()) })
	decoder := yaml.NewYAMLOrJSONDecoder(f, 4096)
	env := &envtest.Environment{BinaryAssetsDirectory: assets, UseExistingCluster: ptr.To(false)}
	for {
		var doc unstructured.Unstructured
		if err := decoder.Decode(&doc); errors.Is(err, io.EOF) {
			break
		} else {
			g.Expect(err).NotTo(HaveOccurred())
		}
		switch doc.GetName() {
		case "clienttrafficpolicies.gateway.envoyproxy.io", "securitypolicies.gateway.envoyproxy.io",
			"envoyextensionpolicies.gateway.envoyproxy.io":
			var def apiextensionsv1.CustomResourceDefinition
			data, err := doc.MarshalJSON()
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(yaml.Unmarshal(data, &def)).To(Succeed())
			env.CRDs = append(env.CRDs, &def)
		}
	}
	g.Expect(env.CRDs).To(HaveLen(3))
	cfg, err := env.Start()
	g.Expect(err).NotTo(HaveOccurred())
	t.Cleanup(func() { g.Expect(env.Stop()).To(Succeed()) })
	c, err := client.New(cfg, client.Options{})
	g.Expect(err).NotTo(HaveOccurred())
	for _, policy := range gateway.RenderAccessPolicies("cluster", "default") {
		opts := &client.CreateOptions{FieldValidation: metav1.FieldValidationStrict}
		g.Expect(c.Create(t.Context(), policy, opts)).To(Succeed(), "%v", policy.GetObjectKind())
	}
}
