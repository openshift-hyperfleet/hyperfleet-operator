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

// The Envoy Gateway spec maps intentionally follow the pinned CRD field names.
//
//nolint:goconst
package gateway

import (
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	hyperfleetv1alpha1 "github.com/openshift-hyperfleet/hyperfleet-operator/api/v1alpha1"
	"github.com/openshift-hyperfleet/hyperfleet-operator/internal/authorino"
	"github.com/openshift-hyperfleet/hyperfleet-operator/internal/component"
	"github.com/openshift-hyperfleet/hyperfleet-operator/internal/tenant"
)

const (
	listenerHTTPS           = "https"
	gatewayGroup            = "gateway.networking.k8s.io"
	envoyGroup              = "gateway.envoyproxy.io"
	authorinoService        = AuthorinoName + "-authorino-authorization"
	authorinoGRPCPort       = int64(50051)
	generalGatewaySelector  = "hyperfleet.io/gateway"
	generalGatewayLabel     = "general"
	wristbandHandoffProgram = `function envoy_on_request(handle)
  local metadata = handle:streamInfo():dynamicMetadata():get("envoy.filters.http.ext_authz")
  local token = metadata and metadata["wristband"]
  if type(token) ~= "string" or token == "" then
    handle:respond({[":status"] = "403"}, "missing gateway wristband")
    return
  end
  handle:headers():replace("authorization", "Bearer " .. token)
end
`
)

// exactDNSHostname requires at least two labels, each a valid DNS-1123 label,
// matching the CRD's admission pattern. The subdomain check alone accepts
// labels longer than the 63-character DNS limit.
func exactDNSHostname(hostname string) bool {
	if !strings.Contains(hostname, ".") || len(validation.IsDNS1123Subdomain(hostname)) != 0 {
		return false
	}
	for label := range strings.SplitSeq(hostname, ".") {
		if len(validation.IsDNS1123Label(label)) != 0 {
			return false
		}
	}
	return true
}

// RenderAccessPolicies builds the policies for the internal HTTPS listener.
// There is deliberately no route here: the reconciler must wait for transport
// trust and these policies before publishing an API route.
func RenderAccessPolicies(crName, namespace string) []client.Object {
	return []client.Object{
		policy(crName, namespace, "ClientTrafficPolicy", map[string]any{
			"headers": map[string]any{
				"earlyRequestHeaders": map[string]any{
					"remove": []any{
						"x-hyperfleet-identity", "x-hyperfleet-system", "x-tenant-tenancy-ocid",
						"x-tenant-compartment", "x-tenant-org", "x-tenant-project", "x-wristband",
					},
				},
			},
		}),
		policy(crName, namespace, "SecurityPolicy", map[string]any{
			"extAuth": map[string]any{
				"failOpen": false,
				"timeout":  "1s",
				"grpc": map[string]any{
					"backendRefs": []any{map[string]any{"name": authorinoService, "port": authorinoGRPCPort}},
				},
			},
		}),
		policy(crName, namespace, "EnvoyExtensionPolicy", map[string]any{
			"lua": []any{map[string]any{"type": "Inline", "inline": wristbandHandoffProgram}},
		}),
	}
}

func policy(crName, namespace, kind string, spec map[string]any) *unstructured.Unstructured {
	spec["targetRefs"] = []any{map[string]any{
		"group": gatewayGroup, "kind": "Gateway", "name": gatewayServiceName, "sectionName": listenerHTTPS,
	}}
	obj := &unstructured.Unstructured{Object: map[string]any{"spec": spec}}
	obj.SetGroupVersionKind(schema.GroupVersionKind{Group: envoyGroup, Version: "v1alpha1", Kind: kind})
	obj.SetName(gatewayServiceName)
	obj.SetNamespace(namespace)
	obj.SetLabels(component.Identity{Name: gatewayServiceName, Component: "gateway", Instance: crName}.Labels())
	return obj
}

// RenderGeneralAuthConfig specializes the shared renderer without changing the
// wristband issuer or exposing a public listener. The operator manages exactly
// one RSA signing Secret and lists it as the wristband signer. machineSAs
// contains the exact local accounts authorized to use the ServiceAccount
// authentication scheme.
func RenderGeneralAuthConfig(
	cr *hyperfleetv1alpha1.HyperFleetConfig, namespace, publicHostname string, machineSAs []string,
) (*unstructured.Unstructured, error) {
	if publicHostname != "" && !exactDNSHostname(publicHostname) {
		return nil, fmt.Errorf("public hostname %q must be an exact, fully qualified DNS hostname", publicHostname)
	}
	if _, err := netip.ParseAddr(publicHostname); err == nil {
		return nil, fmt.Errorf("public hostname %q must be a DNS name, not an IP address", publicHostname)
	}
	model, err := tenant.ForBundle(cr.Spec.Bundle)
	if err != nil {
		return nil, err
	}
	obj, err := AuthConfig(cr, namespace, model, machineSAs, []authorino.SigningKeyRef{{
		Name:      WristbandSigningKeySecretName,
		Algorithm: WristbandAlgorithm,
	}})
	if err != nil {
		return nil, err
	}
	labels := obj.GetLabels()
	if labels == nil {
		labels = make(map[string]string)
	}
	labels[generalGatewaySelector] = generalGatewayLabel
	obj.SetLabels(labels)
	if publicHostname != "" {
		hosts, _, err := unstructured.NestedStringSlice(obj.Object, "spec", "hosts")
		if err != nil {
			return nil, err
		}
		if !slices.Contains(hosts, publicHostname) {
			if err := unstructured.SetNestedStringSlice(obj.Object, append(hosts, publicHostname), "spec", "hosts"); err != nil {
				return nil, err
			}
		}
	}
	return obj, nil
}
