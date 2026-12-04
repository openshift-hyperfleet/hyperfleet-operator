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
	"context"
	"fmt"
	"slices"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	gatewayAPI = "gateway.networking.k8s.io/v1"
	envoyAPI   = "gateway.envoyproxy.io/v1alpha1"
	certAPI    = "cert-manager.io/v1"
)

type gatewayAPIResource struct {
	groupVersion, resource, kind string
	namespaced                   bool
}

// Include the cluster-scoped GatewayClass in the startup check, but not in the
// set of owned operands. These versions are served by the pinned installer.
var requiredGatewayAPIs = []gatewayAPIResource{
	{gatewayAPI, "gatewayclasses", gatewayClassKind, false},
	{gatewayAPI, "gateways", "Gateway", true},
	{gatewayAPI, "httproutes", "HTTPRoute", true},
	{gatewayAPI, "backendtlspolicies", "BackendTLSPolicy", true},
	{envoyAPI, "envoyproxies", "EnvoyProxy", true},
	{envoyAPI, "clienttrafficpolicies", "ClientTrafficPolicy", true},
	{envoyAPI, "securitypolicies", "SecurityPolicy", true},
	{envoyAPI, "envoyextensionpolicies", "EnvoyExtensionPolicy", true},
	{certAPI, "issuers", "Issuer", true},
	{certAPI, "certificates", "Certificate", true},
	{"operator.authorino.kuadrant.io/v1beta1", "authorinos", "Authorino", true},
	{"authorino.kuadrant.io/v1beta3", "authconfigs", "AuthConfig", true},
}

type resourceDiscovery interface {
	ServerResourcesForGroupVersion(string) (*metav1.APIResourceList, error)
}

type definitionReader interface {
	Get(context.Context, string, metav1.GetOptions) (*apiextensionsv1.CustomResourceDefinition, error)
}

// DiscoverGatewayWatches returns an all-or-nothing set of namespaced gateway
// watch objects. Missing APIs are normal for base installs; a discovery or
// authorization error must not masquerade as an absent prerequisite.
func DiscoverGatewayWatches(
	ctx context.Context, discovery resourceDiscovery, definitions definitionReader,
) (objects []client.Object, missing []string, err error) {
	lists := map[string]*metav1.APIResourceList{}
	for _, api := range requiredGatewayAPIs {
		if _, checked := lists[api.groupVersion]; !checked {
			list, err := discovery.ServerResourcesForGroupVersion(api.groupVersion)
			if err != nil && !apierrors.IsNotFound(err) {
				return nil, nil, fmt.Errorf("discover %s: %w", api.groupVersion, err)
			}
			lists[api.groupVersion] = list
		}
		list := lists[api.groupVersion]
		if list == nil || !slices.ContainsFunc(list.APIResources, api.matches) {
			missing = append(missing, api.groupVersion+"/"+api.resource)
		}
	}
	if len(missing) != 0 {
		return nil, missing, nil
	}

	for _, api := range requiredGatewayAPIs {
		gv := schema.FromAPIVersionAndKind(api.groupVersion, api.kind)
		name := api.resource + "." + gv.Group
		def, err := definitions.Get(ctx, name, metav1.GetOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			return nil, nil, fmt.Errorf("read gateway API definition %s: %w", name, err)
		}
		if apierrors.IsNotFound(err) || !definitionReady(def, gv.Version) {
			missing = append(missing, api.groupVersion+"/"+api.resource)
			continue
		}
		if api.namespaced {
			obj := &unstructured.Unstructured{}
			obj.SetGroupVersionKind(gv)
			objects = append(objects, obj)
		}
	}
	if len(missing) != 0 {
		return nil, missing, nil
	}
	return objects, nil, nil
}

func (api gatewayAPIResource) matches(resource metav1.APIResource) bool {
	return resource.Name == api.resource && resource.Kind == api.kind && resource.Namespaced == api.namespaced
}

func definitionReady(def *apiextensionsv1.CustomResourceDefinition, version string) bool {
	if !def.DeletionTimestamp.IsZero() {
		return false
	}
	return slices.ContainsFunc(def.Status.Conditions, func(c apiextensionsv1.CustomResourceDefinitionCondition) bool {
		return c.Type == apiextensionsv1.Established && c.Status == apiextensionsv1.ConditionTrue
	}) && slices.ContainsFunc(def.Spec.Versions, func(v apiextensionsv1.CustomResourceDefinitionVersion) bool {
		return v.Name == version && v.Served
	})
}
