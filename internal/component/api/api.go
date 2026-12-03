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

package api

import (
	"context"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	hyperfleetv1alpha1 "github.com/openshift-hyperfleet/hyperfleet-operator/api/v1alpha1"
	"github.com/openshift-hyperfleet/hyperfleet-operator/internal/component"
)

// RelatedImageEnv is the release image override supplied by the bundle CSV.
const RelatedImageEnv = "RELATED_IMAGE_HYPERFLEET_API"

// DefaultImage is the compatibility fallback for development without an image
// override. Konflux sets RelatedImageEnv in release bundles independently of this
// fallback. The API must support the rendered entity/JWT config and database
// HYPERFLEET_DATABASE_*_FILE variables (v0.4.0+).
const DefaultImage = "quay.io/redhat-services-prod/hyperfleet-tenant/hyperfleet/hyperfleet-api:0.4.0"

// JWTOptions is internal JWT wiring. The API cannot start with JWT enabled and no issuer or JWKS, so JWT stays nil until the bundle supplies them.
// Temporary until HYPERFLEET-1534 decides how the bundle provides these.
type JWTOptions struct {
	IssuerURL      string
	Audience       string
	JWKCertURL     string
	JWKSSecretName string
}

// Component renders the HyperFleet API operand. It satisfies the bundle.Component
// contract structurally (no import of internal/bundle, avoiding an import cycle:
// bundle imports this package). It carries only rendering inputs and never
// touches the cluster; the controller applies what Render produces.
type Component struct {
	// Image is the API container image. Empty falls back to DefaultImage.
	Image string
	// Namespace is the operator's own namespace, where all operands live.
	Namespace string
	// Entities is the bundle-specific entity registration list rendered into
	// config.yaml. It is supplied by internal/bundle, which owns the
	// per-bundle entity sets; an empty list renders no `entities:` key.
	Entities []EntityDescriptor
	JWT      *JWTOptions
}

// Options carries the non-image, non-namespace inputs to New. It is a struct so
// callers name each field (both are easy to swap as bare positional arguments)
// and so future inputs can be added without changing the signature.
type Options struct {
	// Entities is the bundle-specific entity registration list.
	Entities []EntityDescriptor
	JWT      *JWTOptions
}

// New constructs the API component for the given image and operator namespace.
func New(image, namespace string, opts Options) *Component {
	return &Component{
		Image:     image,
		Namespace: namespace,
		Entities:  opts.Entities,
		JWT:       opts.JWT,
	}
}

// Name identifies the component in logs and the app.kubernetes.io/component label.
func (c *Component) Name() string {
	return ComponentName
}

// Rollout returns the ConfigMap and Deployment names the controller uses to
// stamp a config-hash annotation for rolling pods on config/secret changes.
func (c *Component) Rollout() component.RolloutTarget {
	return component.RolloutTarget{
		ConfigEntries: []component.ConfigEntry{
			{ConfigMapName: ConfigMapName, ConfigFileKey: ConfigFileKey},
		},
		DeploymentName: ResourceName,
	}
}

// ReferencedSecrets returns the Secrets the API pods consume. The database
// Secret is always referenced; TLS and JWKS Secrets are conditional.
func (c *Component) ReferencedSecrets(cr *hyperfleetv1alpha1.HyperFleetConfig) []component.SecretReference {
	refs := []component.SecretReference{
		{Role: "database", SecretName: cr.Spec.API.Database.SecretRef.Name},
	}
	if cr.Spec.API.TLS != nil {
		refs = append(refs, component.SecretReference{
			Role:       "tls",
			SecretName: cr.Spec.API.TLS.SecretRef.Name,
		})
	}
	if c.JWT != nil && c.JWT.JWKSSecretName != "" {
		refs = append(refs, component.SecretReference{
			Role:       "jwks",
			SecretName: c.JWT.JWKSSecretName,
		})
	}
	return refs
}

// Render returns the full desired-state operand set for the API, in a
// dependency-friendly order (identity and RBAC before the workload that uses
// them). It is a pure function of its inputs: no cluster reads or writes.
//
// The config.yaml content, database env, and conditional TLS mounts are
// derived from the CR spec here (HYPERFLEET-1408). The content-hash rollout
// annotation is NOT set here — it depends on referenced Secret *data*, which
// only the controller can read; the controller stamps it after Render. The ctx
// is part of the contract (later components may need it) but is unused here.
func (c *Component) Render(_ context.Context, cr *hyperfleetv1alpha1.HyperFleetConfig) ([]client.Object, error) {
	image := c.Image
	if image == "" {
		image = DefaultImage
	}

	jwtEnabled := c.JWT != nil
	var jwtIssuer, jwtAudience, jwkURL, jwkFile string
	if jwtEnabled {
		jwtIssuer = c.JWT.IssuerURL
		jwtAudience = c.JWT.Audience
		if jwtAudience == "" {
			jwtAudience = cr.Spec.Authentication.Audience
			if jwtAudience == "" {
				jwtAudience = hyperfleetv1alpha1.DefaultAuthenticationAudience
			}
		}
		jwkURL, jwkFile = c.resolveJWKSource()
	}

	configYAML, err := renderConfig(configInput{
		TLSEnabled:  cr.Spec.API.TLS != nil,
		Entities:    c.Entities,
		JWTEnabled:  jwtEnabled,
		Issuer:      jwtIssuer,
		Audience:    jwtAudience,
		JWKCertURL:  jwkURL,
		JWKCertFile: jwkFile,
	})
	if err != nil {
		return nil, fmt.Errorf("render api config: %w", err)
	}

	return []client.Object{
		serviceAccount(cr, c.Namespace),
		role(cr, c.Namespace),
		roleBinding(cr, c.Namespace),
		configMap(cr, c.Namespace, configYAML),
		service(cr, c.Namespace),
		c.deployment(cr, image, c.Namespace),
	}, nil
}

func (c *Component) resolveJWKSource() (url, file string) {
	if c.JWT == nil {
		return "", ""
	}
	if c.JWT.JWKSSecretName != "" {
		return "", jwksFilePath
	}
	return c.JWT.JWKCertURL, ""
}

// TLSEnabled reports whether the CR enables TLS on the API listener.
func TLSEnabled(cr *hyperfleetv1alpha1.HyperFleetConfig) bool {
	return cr.Spec.API.TLS != nil
}

// APIBaseURL is the in-cluster base URL clients (the Sentinels) use to reach
// the API Service. It uses the Service's fully qualified DNS name so the
// hostname matches the SAN a certificate for the Service carries
// (hyperfleet-api.<namespace>.svc); see the CR reference's TLS section.
func APIBaseURL(cr *hyperfleetv1alpha1.HyperFleetConfig, namespace string) string {
	return fmt.Sprintf("%s://%s.%s.svc:%d", apiScheme(cr), ResourceName, namespace, portHTTP)
}

// Conditions reports the component's health as metav1.Conditions, derived from
// the live state of the Deployment Render produced (already updated in place by
// apply.Objects with the server's current status — see bundle.Component). It
// never reads the cluster itself.
//
// Available reflects whether the Deployment is up: True only once all desired
// replicas are ready, distinguishing "not present at all" (DeploymentUnavailable)
// from "up but partially ready" (DeploymentNotReady). Progressing is derived from
// replica-count/generation lag rather than trusting the Deployment's own
// "Progressing" condition Reason verbatim, since that built-in condition stays
// True/NewReplicaSetAvailable even at steady state, which is not what
// HyperFleetConfig's Progressing means. The one exception is the
// ProgressDeadlineExceeded reason, which has no replica-count equivalent: it
// is trusted for the current generation and reported as Progressing=False and
// Degraded=True.
func (c *Component) Conditions(_ context.Context, _ *hyperfleetv1alpha1.HyperFleetConfig, applied []client.Object) ([]metav1.Condition, error) {
	dep := findDeployment(applied)
	return []metav1.Condition{
		availableCondition(dep),
		progressingCondition(dep),
		component.DegradedCondition(dep, "API"),
	}, nil
}

// findDeployment returns the API Deployment from applied, or nil if absent.
func findDeployment(applied []client.Object) *appsv1.Deployment {
	for _, o := range applied {
		if dep, ok := o.(*appsv1.Deployment); ok && dep.Name == ResourceName {
			return dep
		}
	}
	return nil
}

// desiredReplicas returns dep.Spec.Replicas, defaulting to 1 to match
// render.go's current fixed baseline (Replicas is not yet configurable).
func desiredReplicas(dep *appsv1.Deployment) int32 {
	if dep.Spec.Replicas != nil {
		return *dep.Spec.Replicas
	}
	return 1
}

// availableCondition derives Available from the Deployment's replica counts.
func availableCondition(dep *appsv1.Deployment) metav1.Condition {
	if dep == nil {
		return metav1.Condition{
			Type:    hyperfleetv1alpha1.ConditionAvailable,
			Status:  metav1.ConditionFalse,
			Reason:  hyperfleetv1alpha1.ReasonDeploymentUnavailable,
			Message: "the API Deployment does not exist",
		}
	}

	desired := desiredReplicas(dep)

	switch {
	case desired == 0:
		return metav1.Condition{
			Type:    hyperfleetv1alpha1.ConditionAvailable,
			Status:  metav1.ConditionTrue,
			Reason:  hyperfleetv1alpha1.ReasonDeploymentAvailable,
			Message: "the API Deployment is scaled to zero",
		}
	case dep.Status.AvailableReplicas == 0:
		return metav1.Condition{
			Type:    hyperfleetv1alpha1.ConditionAvailable,
			Status:  metav1.ConditionFalse,
			Reason:  hyperfleetv1alpha1.ReasonDeploymentUnavailable,
			Message: "the API Deployment has no available replicas",
		}
	case dep.Status.AvailableReplicas < desired:
		return metav1.Condition{
			Type:    hyperfleetv1alpha1.ConditionAvailable,
			Status:  metav1.ConditionFalse,
			Reason:  hyperfleetv1alpha1.ReasonDeploymentNotReady,
			Message: fmt.Sprintf("the API Deployment has %d/%d replicas available", dep.Status.AvailableReplicas, desired),
		}
	default:
		return metav1.Condition{
			Type:    hyperfleetv1alpha1.ConditionAvailable,
			Status:  metav1.ConditionTrue,
			Reason:  hyperfleetv1alpha1.ReasonDeploymentAvailable,
			Message: "the API Deployment is available",
		}
	}
}

// progressingCondition derives Progressing from the same signals Kubernetes
// uses for a complete Deployment rollout: the controller has observed the
// latest generation, all desired replicas are updated, no old replicas remain,
// and every updated replica is available. When the Deployment has exceeded its
// progress deadline, Progressing is False — progress has stopped.
func progressingCondition(dep *appsv1.Deployment) metav1.Condition {
	if dep == nil {
		return metav1.Condition{
			Type:    hyperfleetv1alpha1.ConditionProgressing,
			Status:  metav1.ConditionTrue,
			Reason:  hyperfleetv1alpha1.ReasonRolloutInProgress,
			Message: "the API Deployment does not exist yet",
		}
	}

	if component.IsProgressDeadlineExceeded(dep) {
		return metav1.Condition{
			Type:    hyperfleetv1alpha1.ConditionProgressing,
			Status:  metav1.ConditionFalse,
			Reason:  hyperfleetv1alpha1.ReasonProgressDeadlineExceeded,
			Message: component.ProgressDeadlineExceededMessage("API"),
		}
	}

	desired := desiredReplicas(dep)

	if dep.Status.ObservedGeneration < dep.Generation ||
		dep.Status.UpdatedReplicas < desired ||
		dep.Status.Replicas != dep.Status.UpdatedReplicas ||
		dep.Status.AvailableReplicas < dep.Status.UpdatedReplicas {
		return metav1.Condition{
			Type:    hyperfleetv1alpha1.ConditionProgressing,
			Status:  metav1.ConditionTrue,
			Reason:  hyperfleetv1alpha1.ReasonRolloutInProgress,
			Message: "the API Deployment rollout has not completed",
		}
	}
	return metav1.Condition{
		Type:    hyperfleetv1alpha1.ConditionProgressing,
		Status:  metav1.ConditionFalse,
		Reason:  hyperfleetv1alpha1.ReasonRolloutComplete,
		Message: "the API Deployment rollout is complete",
	}
}
