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

// Package desirestore renders the Desire Store workload and its Authorino
// AuthConfigs. The builders are pure functions and never touch the cluster.
package desirestore

import (
	"fmt"
	"regexp"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	hyperfleetv1alpha1 "github.com/openshift-hyperfleet/hyperfleet-operator/api/v1alpha1"
	"github.com/openshift-hyperfleet/hyperfleet-operator/internal/authorino"
	"github.com/openshift-hyperfleet/hyperfleet-operator/internal/component"
)

// partitionPattern is the ManagementClusterRegistration partition format: a DNS
// label, because the partition also selects the gateway host and is compared
// inside a CEL predicate.
var partitionPattern = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

const (
	// partitionPathShape fails closed on any path that is not exactly a Desire
	// Store route, so the partition extracted below can only come from the
	// route's own /partitions/{partition} segment: no other prefix, and no
	// segment that starts with a dot or a percent sign, which blocks dot
	// segments such as %2e%2e. A "%" later in a segment is allowed: clients may
	// percent-encode an id or query value, and an encoded slash stays inside one
	// segment, so it cannot change the partition.
	partitionPathShape = "request.path.matches('^/api/hyperfleet/desire-store/v1/partitions/" +
		"[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?(/[^.%/][^/]*)*/?$')"
	pathPartition = "request.path.split('/partitions/')[1].split('/')[0]"
)

// WristbandIssuer is the issuer URL the Desire Store API validates
// wristbands against. Every Desire Store AuthConfig shares it.
func WristbandIssuer(namespace string) string {
	return authorino.WristbandIssuer(AuthorinoName, namespace, FleetScopedAuthConfigName, "x-wristband")
}

// wristbandResponse delivers the raw wristband JWT to the API in x-wristband,
// its only credential; it is not also emitted as ext_authz dynamic metadata.
func wristbandResponse(namespace string, claims map[string]any, signingKeyRefs []any) map[string]any {
	return map[string]any{"success": map[string]any{"headers": map[string]any{
		"x-wristband": authorino.Wristband(WristbandIssuer(namespace), signingKeyRefs, claims),
	}}}
}

// BindingAuthConfig renders the per-registration binding AuthConfig.
// The wristband is signed with the first of signingKeys and every
// key is published; the caller owns provisioning and rotating the Secrets.
//
// TODO(HYPERFLEET-1967): the reconcile loop that renders one AuthConfig per
// registration must pass the registrations through UniqueRegistrations first,
// render only the unique ones and report the duplicates.
func BindingAuthConfig(
	reg hyperfleetv1alpha1.ManagementClusterRegistration,
	namespace, baseHost string,
	signingKeys []authorino.SigningKeyRef,
) (*unstructured.Unstructured, error) {
	if baseHost == "" {
		return nil, fmt.Errorf("desire-store baseHost must not be empty")
	}
	if BindingName(reg.Name) == FleetScopedAuthConfigName {
		return nil, fmt.Errorf("registration %q would render an AuthConfig named like the fleet-scoped one", reg.Name)
	}
	keyRefs, err := authorino.SigningKeyRefs(signingKeys, WristbandAlgorithm)
	if err != nil {
		return nil, err
	}
	partition := reg.Spec.Partition
	if !partitionPattern.MatchString(partition) {
		return nil, fmt.Errorf("partition %q is not a DNS label", partition)
	}
	issuer := reg.Spec.IssuerURL
	partitionPredicate := fmt.Sprintf("%s == '%s'", pathPartition, partition)

	claims := map[string]any{
		"aud":             authorino.Literal(wristbandAudience),
		"hf_caller_class": authorino.Literal(callerClassRemoteApplier),
		"hf_identity":     authorino.Expression("auth.identity.sub"),
		partitionClaim:    authorino.Literal(partition),
	}

	labels := component.Identity{Name: ResourceName, Component: ResourceName, Instance: reg.Name}.Labels()
	labels[LabelKey] = LabelBinding
	return authorino.AuthConfig(BindingName(reg.Name), namespace, labels, map[string]any{
		"hosts": []any{fmt.Sprintf("%s.%s", partition, baseHost)},
		"authentication": map[string]any{
			reg.Name + "-applier": map[string]any{
				"jwt": map[string]any{
					"issuerUrl": issuer,
					"issuer":    issuer,
					"audiences": []any{reg.Spec.Audience},
				},
			},
		},
		"authorization": map[string]any{
			reg.Name + "-binding": authorino.PatternMatching(
				authorino.When("auth.identity.sub", "eq", reg.Spec.Subject),
				authorino.Predicate(partitionPathShape),
				authorino.Predicate(partitionPredicate),
				authorino.Predicate("auth.identity.exp - auth.identity.iat <= 3600"),
			),
		},
		"response": wristbandResponse(namespace, claims, keyRefs),
	}), nil
}

// FleetScopedAuthConfig renders the base-host AuthConfig for Hub callers.
// baseHost is mandatory. signingKeys behave as in BindingAuthConfig.
func FleetScopedAuthConfig(
	namespace, baseHost string,
	allowedSubjects []string,
	signingKeys []authorino.SigningKeyRef,
) (*unstructured.Unstructured, error) {
	if baseHost == "" {
		return nil, fmt.Errorf("desire-store baseHost must not be empty")
	}
	keyRefs, err := authorino.SigningKeyRefs(signingKeys, WristbandAlgorithm)
	if err != nil {
		return nil, err
	}

	claims := map[string]any{
		"aud":             authorino.Literal(wristbandAudience),
		"hf_caller_class": authorino.Literal(callerClassFleetScoped),
		"hf_identity":     authorino.Selector("auth.identity.user.username"),
		partitionClaim:    authorino.Expression(pathPartition),
	}

	labels := component.Identity{Name: ResourceName, Component: ResourceName, Instance: FleetScopedAuthConfigName}.Labels()
	labels[LabelKey] = LabelFleetScoped
	return authorino.AuthConfig(FleetScopedAuthConfigName, namespace, labels, map[string]any{
		"hosts": []any{baseHost},
		"authentication": map[string]any{
			"desire-store-fleet": map[string]any{
				"kubernetesTokenReview": map[string]any{"audiences": []any{tokenReviewAudience}},
			},
		},
		"authorization": map[string]any{
			"allow-hub-callers": authorino.PatternMatching(authorino.When(
				"auth.identity.user.username", "matches", authorino.ServiceAccountSubjectPattern(namespace, allowedSubjects))),
			"require-partition-path": authorino.PatternMatching(
				authorino.Predicate(partitionPathShape)),
		},
		"response": wristbandResponse(namespace, claims, keyRefs),
	}), nil
}

// BindingName returns the binding AuthConfig name for a registration.
func BindingName(registrationName string) string {
	return ResourceName + "-" + registrationName
}
