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
	"errors"
	"slices"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

type gatewayDiscoveryStub map[string]*metav1.APIResourceList

func (d gatewayDiscoveryStub) ServerResourcesForGroupVersion(gv string) (*metav1.APIResourceList, error) {
	if result := d[gv]; result != nil {
		return result, nil
	}
	return nil, apierrors.NewNotFound(schema.GroupResource{}, gv)
}

type gatewayDefinitionStub func(string) (*apiextensionsv1.CustomResourceDefinition, error)

func (f gatewayDefinitionStub) Get(
	_ context.Context, name string, _ metav1.GetOptions,
) (*apiextensionsv1.CustomResourceDefinition, error) {
	return f(name)
}

type failedDiscovery struct{ err error }

func (d failedDiscovery) ServerResourcesForGroupVersion(string) (*metav1.APIResourceList, error) {
	return nil, d.err
}

func testGatewayAPIs() (gatewayDiscoveryStub, map[string]*apiextensionsv1.CustomResourceDefinition) {
	lists := gatewayDiscoveryStub{}
	definitions := map[string]*apiextensionsv1.CustomResourceDefinition{}
	for _, api := range requiredGatewayAPIs {
		if lists[api.groupVersion] == nil {
			lists[api.groupVersion] = &metav1.APIResourceList{GroupVersion: api.groupVersion}
		}
		list := lists[api.groupVersion]
		list.APIResources = append(list.APIResources, metav1.APIResource{
			Name: api.resource, Kind: api.kind, Namespaced: api.namespaced,
		})
		gv := schema.FromAPIVersionAndKind(api.groupVersion, api.kind)
		definitions[api.resource+"."+gv.Group] = &apiextensionsv1.CustomResourceDefinition{
			Spec: apiextensionsv1.CustomResourceDefinitionSpec{
				Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{Name: gv.Version, Served: true}},
			},
			Status: apiextensionsv1.CustomResourceDefinitionStatus{
				Conditions: []apiextensionsv1.CustomResourceDefinitionCondition{{
					Type: apiextensionsv1.Established, Status: apiextensionsv1.ConditionTrue,
				}},
			},
		}
	}
	return lists, definitions
}

func TestDiscoverGatewayWatches(t *testing.T) {
	const (
		routes = "httproutes"
		fqdn   = routes + ".gateway.networking.k8s.io"
	)
	for _, test := range []struct {
		name    string
		change  func(gatewayDiscoveryStub, map[string]*apiextensionsv1.CustomResourceDefinition)
		missing string
	}{
		{name: "complete"},
		{
			name: "partial discovery",
			change: func(lists gatewayDiscoveryStub, _ map[string]*apiextensionsv1.CustomResourceDefinition) {
				list := lists[gatewayAPI]
				list.APIResources = slices.DeleteFunc(list.APIResources, func(api metav1.APIResource) bool {
					return api.Name == routes
				})
			},
			missing: gatewayAPI + "/" + routes,
		},
		{
			name: "definition not established",
			change: func(_ gatewayDiscoveryStub, defs map[string]*apiextensionsv1.CustomResourceDefinition) {
				defs[fqdn].Status.Conditions = nil
			},
			missing: gatewayAPI + "/" + routes,
		},
		{
			name: "version no longer served",
			change: func(_ gatewayDiscoveryStub, defs map[string]*apiextensionsv1.CustomResourceDefinition) {
				defs[fqdn].Spec.Versions[0].Served = false
			},
			missing: gatewayAPI + "/" + routes,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			lists, definitions := testGatewayAPIs()
			if test.change != nil {
				test.change(lists, definitions)
			}
			watches, missing, err := DiscoverGatewayWatches(t.Context(), lists, gatewayDefinitionStub(
				func(name string) (*apiextensionsv1.CustomResourceDefinition, error) {
					return definitions[name], nil
				},
			))
			if err != nil {
				t.Fatal(err)
			}
			if test.missing != "" {
				if len(watches) != 0 || !slices.Equal(missing, []string{test.missing}) {
					t.Fatalf("got %d watches, missing %v; want no watches and only %v missing", len(watches), missing, test.missing)
				}
				return
			}
			if len(watches) != len(requiredGatewayAPIs)-1 || len(missing) != 0 {
				t.Fatalf("got %d watches, missing %v; want all namespaced gateway kinds", len(watches), missing)
			}
			for _, watch := range watches {
				if watch.GetObjectKind().GroupVersionKind().Kind == gatewayClassKind {
					t.Error("GatewayClass is cluster-scoped and must not be watched as an owned operand")
				}
			}
		})
	}
}

func TestGatewayWatchDiscoveryAbsenceAndFailures(t *testing.T) {
	noCRDReads := gatewayDefinitionStub(func(name string) (*apiextensionsv1.CustomResourceDefinition, error) {
		t.Fatalf("unexpected startup read of %s without complete discovery", name)
		return nil, nil
	})
	watches, missing, err := DiscoverGatewayWatches(t.Context(), gatewayDiscoveryStub{}, noCRDReads)
	if err != nil || len(watches) != 0 || len(missing) != len(requiredGatewayAPIs) {
		t.Fatalf("base discovery: %d watches, missing %v, error %v", len(watches), missing, err)
	}
	denied := apierrors.NewForbidden(schema.GroupResource{}, "", errors.New("denied"))
	_, _, err = DiscoverGatewayWatches(t.Context(), failedDiscovery{denied}, noCRDReads)
	if !apierrors.IsForbidden(err) {
		t.Fatalf("discovery error = %v, want forbidden", err)
	}
	lists, _ := testGatewayAPIs()
	_, _, err = DiscoverGatewayWatches(t.Context(), lists, gatewayDefinitionStub(
		func(string) (*apiextensionsv1.CustomResourceDefinition, error) { return nil, denied },
	))
	if !apierrors.IsForbidden(err) {
		t.Fatalf("definition read error = %v, want forbidden", err)
	}
}
