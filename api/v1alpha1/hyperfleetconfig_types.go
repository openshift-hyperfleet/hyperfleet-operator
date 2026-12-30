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

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// NOTE: json tags are required. Any new fields you add must have json tags for
// the fields to be serialized. Run "make generate manifests" after editing.

// SingletonName is the only permitted name for a HyperFleetConfig. The resource
// is a cluster-scoped singleton: a CEL validation rule pins the name to
// "cluster", and cluster-scoped name uniqueness then guarantees at most one
// instance (a second create is rejected by the API server as AlreadyExists, not
// by CEL, since CEL cannot see other objects). No admission webhooks are used
// (see architecture ADR-0019).
const SingletonName = "cluster"

const DefaultAuthenticationAudience = "hyperfleet-api"

// BundleType selects one of the operator-internal bundle definitions. It is a
// selector only: the CR carries the choice of a bundle, never its contents. The
// bundle controller (HYPERFLEET-1407) resolves the selected bundle into a
// concrete component set.
//
// These constants are the single source of truth for the valid bundle values
// and MUST stay in lockstep with the bundle definitions shipped inside the
// operator. Adding a bundle means adding a constant here and the matching enum
// value in the +kubebuilder:validation:Enum marker below.
//
// +kubebuilder:validation:Enum=cloud-capi;onprem-agent
type BundleType string

const (
	// BundleCloudCAPI is the cloud, CAPI-based provisioning deployment
	// (managed OpenShift on a public cloud).
	BundleCloudCAPI BundleType = "cloud-capi"
	// BundleOnPremAgent is the on-premise, air-gapped (agent-based) deployment.
	BundleOnPremAgent BundleType = "onprem-agent"
)

// AllBundleTypes is the Go-level source of truth for the valid BundleType
// values. The +kubebuilder:validation:Enum marker on BundleType must list
// exactly these values; the lockstep guard test creates a HyperFleetConfig with
// each entry and fails if any is not accepted by the CRD, catching drift between
// the constants and the enum marker.
var AllBundleTypes = []BundleType{BundleCloudCAPI, BundleOnPremAgent}

// SizingProfile expresses sizing intent, not replica engineering. The operator
// maps each profile to concrete replicas, resource requests/limits and HPA/PDB
// defaults for the operand.
//
// +kubebuilder:validation:Enum=small;medium;large
type SizingProfile string

const (
	// SizingProfileSmall is the default, lowest-footprint sizing profile.
	SizingProfileSmall SizingProfile = "small"
	// SizingProfileMedium is a mid-range sizing profile.
	SizingProfileMedium SizingProfile = "medium"
	// SizingProfileLarge is the highest-footprint sizing profile.
	SizingProfileLarge SizingProfile = "large"
)

// AllSizingProfiles is the Go-level source of truth for the valid SizingProfile
// values; it must match the +kubebuilder:validation:Enum marker on
// SizingProfile (asserted by the lockstep guard test).
var AllSizingProfiles = []SizingProfile{SizingProfileSmall, SizingProfileMedium, SizingProfileLarge}

// Condition types reported on HyperFleetConfig status. This is deliberate
// operator-layer vocabulary describing installation health, and is distinct from
// the HyperFleet API's own resource-condition vocabulary (Available/Ready/
// Reconciled/LastKnownReconciled/per-adapter; see architecture ADR-0007 and
// ADR-0008). Populated by the bundle controller as of HYPERFLEET-1409.
const (
	// ConditionAvailable is True when the installed operand (the API) is
	// deployed and healthy.
	ConditionAvailable = "Available"
	// ConditionProgressing is True while the operator is actively rolling out a
	// change to the operand.
	ConditionProgressing = "Progressing"
	// ConditionDegraded is True when the operator cannot reach or maintain the
	// desired state.
	ConditionDegraded = "Degraded"
)

// Reason strings for the operator-layer conditions above (HYPERFLEET-1409).
// These are published API vocabulary — partners may read status.conditions[].reason
// — so every writer of a condition must use one of these constants rather than an
// ad hoc string, and the set must stay documented in
// docs/hyperfleetconfig-reference.md.
const (
	// ReasonDeploymentAvailable: Available=True — the operand Deployment reports
	// Available and all desired replicas are ready.
	ReasonDeploymentAvailable = "DeploymentAvailable"
	// ReasonDeploymentUnavailable: Available=False — the operand Deployment is
	// missing or has zero available replicas.
	ReasonDeploymentUnavailable = "DeploymentUnavailable"
	// ReasonDeploymentNotReady: Available=False — the operand Deployment exists
	// with some, but not all, replicas ready.
	ReasonDeploymentNotReady = "DeploymentNotReady"
	// ReasonRolloutInProgress: Progressing=True — the operand Deployment has not
	// finished rolling out its current generation.
	ReasonRolloutInProgress = "RolloutInProgress"
	// ReasonRolloutComplete: Progressing=False — the operand Deployment is fully
	// rolled out and stable.
	ReasonRolloutComplete = "RolloutComplete"
	// ReasonAsExpected: Degraded=False — no failure signal (ClusterOperator
	// convention default).
	ReasonAsExpected = "AsExpected"
	// ReasonReferencedSecretMissing: Degraded=True — a Secret referenced by the
	// spec (database or TLS) does not exist in the operator's namespace.
	ReasonReferencedSecretMissing = "ReferencedSecretMissing"
	// ReasonReconcileError: Degraded=True — a component failed to render or apply during the most recent reconcile.
	ReasonReconcileError = "ReconcileError"
	// ReasonProgressDeadlineExceeded: Degraded=True / Progressing=False — an
	// operand Deployment has exceeded its progress deadline; the rollout has
	// stalled and may require intervention.
	ReasonProgressDeadlineExceeded = "ProgressDeadlineExceeded"
)

// SecretReference references a Secret by name. Referenced Secrets must live in
// the operator's own namespace: because HyperFleetConfig is cluster-scoped, no
// namespace field is exposed (name-only + operator-namespace convention, decided
// in the HYPERFLEET-1406 API review).
//
// The operator-namespace constraint is convention-only at the schema level —
// CEL sees no cross-object/namespace state, and ADR-0019 rules out webhooks —
// but the reconciler resolves active components' references in its own namespace
// and surfaces ConditionDegraded / ReasonReferencedSecretMissing when one is
// absent (HYPERFLEET-1409).
// TODO(HYPERFLEET-1512): decide whether any further enforcement (e.g. rejecting
// reconciliation outright) belongs here.
type SecretReference struct {
	// name is the name of the Secret in the operator's namespace. It must be a
	// valid DNS-1123 subdomain, matching what k8s.io/apimachinery/pkg/util/validation
	// enforces for Secret names (IsDNS1123Subdomain, max length 253), so an
	// unresolvable reference is rejected at admission rather than failing opaquely
	// when the reference is later resolved.
	//
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	Name string `json:"name"`

	// Maintainer note (free-standing so it stays out of the generated CRD
	// description): the MaxLength and Pattern markers on name are literal copies of
	// apimachinery's DNS1123SubdomainMaxLength (253) and dns1123SubdomainFmt. They
	// can't reference those symbols — controller-gen markers accept only literal
	// values, and the format constant is unexported — so keep them in sync by hand
	// if k8s.io/apimachinery/pkg/util/validation ever changes.
}

// DatabaseSpec configures the HyperFleet API's connection to its external
// PostgreSQL database. The database is partner-provided; the operator never
// provisions it.
type DatabaseSpec struct {
	// secretRef references a Secret holding the database connection credentials.
	// The Secret must provide the keys db.host, db.port, db.name, db.user and
	// db.password, and ca.crt (the PostgreSQL server CA bundle).
	//
	// +kubebuilder:validation:Required
	SecretRef SecretReference `json:"secretRef"`
}

type DesireStoreDatabaseSpec struct {
	// migrationSecretRef supplies the schema owner's database credentials and CA.
	// The Secret keys are db.host, db.port, db.name, db.user, db.password, ca.crt.
	// +kubebuilder:validation:Required
	MigrationSecretRef SecretReference `json:"migrationSecretRef"`

	// runtimeSecretRef supplies the runtime database credentials and CA.
	// The Secret keys are db.host, db.port, db.name, db.user, db.password, ca.crt.
	// +kubebuilder:validation:Required
	RuntimeSecretRef SecretReference `json:"runtimeSecretRef"`
}

// DesireStoreSpec configures the Desire Store database.
type DesireStoreSpec struct {
	// database references the external PostgreSQL credentials.
	// +kubebuilder:validation:Required
	Database DesireStoreDatabaseSpec `json:"database"`
}

// TenantDimensionSource defines the source of a tenant dimension value: a JWT claim or a fixed value. Exactly one of claim or value must be set. This field name and its semantics are a v1alpha1 compatibility commitment.
//
// +kubebuilder:validation:XValidation:rule="(has(self.claim) && size(self.claim) != 0 && (!has(self.value) || size(self.value) == 0)) || ((!has(self.claim) || size(self.claim) == 0) && has(self.value) && size(self.value) != 0)",message="exactly one of claim or value must be set"
type TenantDimensionSource struct {
	// claim is the JWT claim to read this dimension from. Mutually exclusive with value. This field name and its semantics are a v1alpha1 compatibility commitment.
	//
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9._-]+$`
	// +optional
	Claim string `json:"claim,omitempty"`

	// value is a fixed dimension value for this provider. Mutually exclusive with claim. Use it when the provider's claims cannot be trusted. This field name and its semantics are a v1alpha1 compatibility commitment.
	//
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=255
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9._-]+$`
	// +optional
	Value string `json:"value,omitempty"`
}

// IdentityProvider declares an external OIDC identity provider whose tokens HyperFleet accepts. The issuer is the list key. This field name and its semantics are a v1alpha1 compatibility commitment.
type IdentityProvider struct {
	// issuer is the OIDC issuer URL, matched against the token's `iss` claim. It must be a valid https URL with a host and without query, fragment or trailing slash. This field name and its semantics are a v1alpha1 compatibility commitment.
	//
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:XValidation:rule="isURL(self) && url(self).getScheme() == 'https' && url(self).getHostname() != ''",message="issuer must be a valid https URL with a host"
	// +kubebuilder:validation:XValidation:rule="!self.contains('?') && !self.contains('#')",message="issuer must not contain a query or a fragment"
	// +kubebuilder:validation:XValidation:rule="!self.endsWith('/')",message="issuer must not end with a trailing slash"
	Issuer string `json:"issuer"`

	// identityClaim is the JWT claim that identifies the caller. Defaults to "sub" when omitted. This field name and its semantics are a v1alpha1 compatibility commitment.
	//
	// +kubebuilder:default="sub"
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9._-]+$`
	// +optional
	IdentityClaim string `json:"identityClaim,omitempty"`

	// tenantDimensions sets the source of each tenant dimension for this provider. A dimension not listed here uses the bundle preset, which reads the claim from the token as is. This field name and its semantics are a v1alpha1 compatibility commitment.
	//
	// +kubebuilder:validation:MaxProperties=8
	// +kubebuilder:validation:XValidation:rule="self.all(x, x.matches('^[A-Za-z0-9._-]{1,63}$'))",message="dimension name must match ^[A-Za-z0-9._-]{1,63}$"
	// +optional
	TenantDimensions map[string]TenantDimensionSource `json:"tenantDimensions,omitempty"`
}

// AuthenticationSpec declares the token audience and the accepted identity providers. This field name and its semantics are a v1alpha1 compatibility commitment.
type AuthenticationSpec struct {
	// audience is the token audience HyperFleet requires. Defaults to "hyperfleet-api" when omitted. This field name and its semantics are a v1alpha1 compatibility commitment.
	//
	// +kubebuilder:default="hyperfleet-api"
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +optional
	Audience string `json:"audience,omitempty"`

	// identityProviders lists accepted identity providers, keyed by issuer. This field name and its semantics are a v1alpha1 compatibility commitment.
	//
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	// +listType=map
	// +listMapKey=issuer
	IdentityProviders []IdentityProvider `json:"identityProviders"`
}

// TLSSpec configures TLS for the API endpoint. The certificate material is
// referenced, not described.
type TLSSpec struct {
	// secretRef references a kubernetes.io/tls Secret (providing tls.crt and
	// tls.key) used to serve the API endpoint.
	//
	// +kubebuilder:validation:Required
	SecretRef SecretReference `json:"secretRef"`

	// caConfigMapName is the operator-namespace ConfigMap containing ca.crt
	// for Envoy to verify this explicit serving certificate. Required only
	// when the gateway is enabled. The operator-managed gateway CA ConfigMap
	// name is reserved; name a separate partner-managed CA bundle.
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	// +kubebuilder:validation:XValidation:rule="self != 'hyperfleet-gateway-ca'",message="must not name the operator-managed gateway CA ConfigMap"
	// +optional
	CAConfigMapName string `json:"caConfigMapName,omitempty"`
}

// APISpec is the partner-facing configuration for the HyperFleet API component,
// which lives in the shared tier of every bundle.
type APISpec struct {
	// database configures the external PostgreSQL connection.
	//
	// +kubebuilder:validation:Required
	Database DatabaseSpec `json:"database"`

	// tls optionally configures TLS for the API endpoint. When omitted, the
	// operator applies its default serving configuration.
	//
	// +optional
	TLS *TLSSpec `json:"tls,omitempty"`

	// profile selects a sizing profile for the API. Defaults to "small".
	//
	// +kubebuilder:default=small
	// +optional
	Profile SizingProfile `json:"profile,omitempty"`
}

// GatewaySpec configures the internal general API gateway.
type GatewaySpec struct {
	// enabled activates the internal gateway. Omission leaves it disabled.
	// +optional
	Enabled bool `json:"enabled,omitempty"`

	// publicHostname adds an exact Authorino host match without exposing the gateway.
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?(\.[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?)+$`
	// +kubebuilder:validation:XValidation:rule="!self.matches('^[0-9]+[.][0-9]+[.][0-9]+[.][0-9]+$')",message="publicHostname must not be an IP address"
	// +optional
	PublicHostname string `json:"publicHostname,omitempty"`
}

// HyperFleetConfigSpec defines the desired state of HyperFleetConfig. It captures
// partner intent only; internal machinery (broker, adapters, sentinel) is never
// expressed here.
// +kubebuilder:validation:XValidation:rule="!has(self.gateway) || !has(self.gateway.enabled) || !self.gateway.enabled || self.bundle == 'cloud-capi'",message="gateway is supported only for cloud-capi"
// +kubebuilder:validation:XValidation:rule="!has(self.gateway) || !has(self.gateway.enabled) || !self.gateway.enabled || !has(self.api.tls) || has(self.api.tls.caConfigMapName)",message="gateway with explicit API TLS requires caConfigMapName"
type HyperFleetConfigSpec struct {
	// bundle selects one of the operator-internal bundle definitions. It is
	// immutable after creation: switching deployments requires recreating the
	// resource.
	//
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="bundle is immutable"
	Bundle BundleType `json:"bundle"`

	// api is the partner-facing configuration for the HyperFleet API component.
	//
	// +kubebuilder:validation:Required
	API APISpec `json:"api"`

	// desireStore configures the Desire Store database.
	// +kubebuilder:validation:Required
	DesireStore DesireStoreSpec `json:"desireStore"`

	// authentication declares the token audience and accepted identity providers. This field name and its semantics are a v1alpha1 compatibility commitment.
	//
	// +kubebuilder:validation:Required
	Authentication AuthenticationSpec `json:"authentication"`

	// gateway is optional and disabled by default.
	// +optional
	Gateway *GatewaySpec `json:"gateway,omitempty"`
}

func (s HyperFleetConfigSpec) GatewayEnabled() bool {
	return s.Gateway != nil && s.Gateway.Enabled
}

// ComponentConditions is the observed health of a single bundle component,
// keyed by its name (e.g. "api" or "sentinel-clusters"). It carries the
// conditions observed for that component during the most recent reconcile.
type ComponentConditions struct {
	// name is the identifier of the bundle component this entry
	// describes, matching the component's Name() (e.g. "api" or
	// "sentinel-clusters").
	//
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`

	// conditions are the current conditions for the component, updated after
	// each reconcile. Recognized types are Available, Progressing, and
	// Degraded. A condition's observedGeneration can lag behind the current
	// .metadata.generation if the reconcile failed before component health
	// was collected; such entries are left untouched until a later,
	// successful reconcile.
	//
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// HyperFleetConfigStatus defines the observed state of HyperFleetConfig. It is
// populated by the bundle controller after every reconcile (HYPERFLEET-1409),
// with the aggregated health of all bundle components in conditions and each
// component's own conditions in components (HYPERFLEET-1653).
type HyperFleetConfigStatus struct {
	// observedGeneration is the .metadata.generation the operator last acted on.
	//
	// +kubebuilder:validation:Minimum=0
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// conditions represent the aggregated health of all bundle components.
	// Recognized types are Available, Progressing and Degraded.
	//
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// components carry the individual conditions observed for each bundle
	// component, keyed by the component's name.
	//
	// +listType=map
	// +listMapKey=name
	// +optional
	Components []ComponentConditions `json:"components,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=hfc
// +kubebuilder:validation:XValidation:rule="self.metadata.name == 'cluster'",message="the only permitted name is 'cluster'; HyperFleetConfig is a cluster-scoped singleton"
// +kubebuilder:printcolumn:name="Bundle",type=string,JSONPath=`.spec.bundle`
// +kubebuilder:printcolumn:name="Profile",type=string,JSONPath=`.spec.api.profile`
// +kubebuilder:printcolumn:name="Available",type=string,JSONPath=`.status.conditions[?(@.type=="Available")].status`
// +kubebuilder:printcolumn:name="Progressing",type=string,JSONPath=`.status.conditions[?(@.type=="Progressing")].status`
// +kubebuilder:printcolumn:name="Degraded",type=string,JSONPath=`.status.conditions[?(@.type=="Degraded")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// HyperFleetConfig is the Schema for the hyperfleetconfigs API. It is a
// cluster-scoped singleton: exactly one instance, named "cluster", is permitted.
type HyperFleetConfig struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +kubebuilder:validation:Required
	Spec   HyperFleetConfigSpec   `json:"spec"`
	Status HyperFleetConfigStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// HyperFleetConfigList contains a list of HyperFleetConfig.
type HyperFleetConfigList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []HyperFleetConfig `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &HyperFleetConfig{}, &HyperFleetConfigList{})
		return nil
	})
}
