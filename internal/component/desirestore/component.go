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

package desirestore

import (
	"context"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	hyperfleetv1alpha1 "github.com/openshift-hyperfleet/hyperfleet-operator/api/v1alpha1"
	"github.com/openshift-hyperfleet/hyperfleet-operator/internal/component"
)

const RelatedImageEnv = "RELATED_IMAGE_HYPERFLEET_DESIRE_STORE"

const (
	dbMountPath = "/etc/hyperfleet/db"
	dbCAKey     = component.DBSecretKeyCA
	// TODO(HYPERFLEET-1967): provision and rotate Authorino JWKS trust before enabling Desire Store.
	jwksCASecretName  = "desire-store-jwks-ca"
	jwksCAKey         = "ca.crt"
	jwksMountPath     = "/etc/hyperfleet/jwks"
	jwksVolume        = "jwks-ca"
	migrationDBVolume = "migration-db"
	runtimeDBVolume   = "runtime-db"
	migrateCommand    = "migrate"
	serveCommand      = "serve"
	tmpVolume         = "tmp"
	dbUsernameEnv     = "HYPERFLEET_DB_USERNAME"
	dbPasswordEnv     = "HYPERFLEET_DB_PASSWORD"
	dbHostEnv         = "HYPERFLEET_DB_HOST"
	dbPortEnv         = "HYPERFLEET_DB_PORT"
	dbNameEnv         = "HYPERFLEET_DB_NAME"
	dbSSLModeEnv      = "HYPERFLEET_DB_SSL_MODE"
	dbRootCertEnv     = "HYPERFLEET_DB_ROOT_CERT_FILE"
	dbHostKey         = component.DBSecretKeyHost
	dbPortKey         = component.DBSecretKeyPort
	dbNameKey         = component.DBSecretKeyName
	dbUserKey         = component.DBSecretKeyUser
	dbPasswordKey     = component.DBSecretKeyPassword
	dbSSLMode         = component.DBSSLMode
	dbConcurrencyEnv  = "HYPERFLEET_DB_MAX_CONCURRENCY"
	dbMaxConcurrency  = "5"
	apiPortName       = "api"
	healthPortName    = "health"
	metricsPortName   = "metrics"
	apiPort           = 8000
	healthPort        = 8080
	metricsPort       = 9090
)

type Component struct {
	Image     string
	Namespace string
}

func (c *Component) Name() string { return ResourceName }

func (c *Component) Rollout() component.RolloutTarget {
	return component.RolloutTarget{DeploymentName: ResourceName}
}

func (c *Component) ReferencedSecrets(cr *hyperfleetv1alpha1.HyperFleetConfig) []component.SecretReference {
	return []component.SecretReference{
		{Role: "migration-database", SecretName: cr.Spec.DesireStore.Database.MigrationSecretRef.Name},
		{Role: "runtime-database", SecretName: cr.Spec.DesireStore.Database.RuntimeSecretRef.Name},
		{Role: "authorino-jwks-ca", SecretName: jwksCASecretName},
	}
}

func databaseEnv(secret string) []corev1.EnvVar {
	env := make([]corev1.EnvVar, 0, 7)
	for _, pair := range [][2]string{
		{dbHostEnv, dbHostKey}, {dbPortEnv, dbPortKey},
		{dbNameEnv, dbNameKey}, {dbUsernameEnv, dbUserKey},
		{dbPasswordEnv, dbPasswordKey},
	} {
		env = append(env, corev1.EnvVar{Name: pair[0], ValueFrom: &corev1.EnvVarSource{
			SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: secret}, Key: pair[1]},
		}})
	}
	return append(env, corev1.EnvVar{Name: dbSSLModeEnv, Value: dbSSLMode},
		corev1.EnvVar{Name: dbRootCertEnv, Value: dbMountPath + "/" + dbCAKey})
}

func (c *Component) Render(_ context.Context, cr *hyperfleetv1alpha1.HyperFleetConfig) ([]client.Object, error) {
	if c.Image == "" {
		return nil, fmt.Errorf("desire store image is required")
	}
	id := component.Identity{Name: ResourceName, Component: ResourceName, Instance: cr.Name}
	migrationSecret := cr.Spec.DesireStore.Database.MigrationSecretRef.Name
	runtimeSecret := cr.Spec.DesireStore.Database.RuntimeSecretRef.Name
	if migrationSecret == "" || runtimeSecret == "" {
		return nil, fmt.Errorf("migration and runtime database Secret names are required")
	}
	security := func() *corev1.SecurityContext {
		return &corev1.SecurityContext{
			AllowPrivilegeEscalation: ptr.To(false),
			ReadOnlyRootFilesystem:   ptr.To(true),
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
			SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		}
	}
	resources := func() corev1.ResourceRequirements {
		return corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("128Mi")},
			Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m"), corev1.ResourceMemory: resource.MustParse("512Mi")},
		}
	}
	issuer := WristbandIssuer(c.Namespace)
	runtimeEnv := append(databaseEnv(runtimeSecret),
		corev1.EnvVar{Name: dbConcurrencyEnv, Value: dbMaxConcurrency},
		corev1.EnvVar{Name: "HYPERFLEET_PARTITION_CLAIM", Value: partitionClaim},
		corev1.EnvVar{Name: "HYPERFLEET_WRISTBAND_ISSUER", Value: issuer},
		corev1.EnvVar{Name: "HYPERFLEET_WRISTBAND_AUDIENCE", Value: wristbandAudience},
		corev1.EnvVar{Name: "HYPERFLEET_WRISTBAND_JWKS_URL", Value: issuer + "/.well-known/openid-connect/certs"},
		corev1.EnvVar{Name: "HYPERFLEET_WRISTBAND_JWKS_CA_FILE", Value: jwksMountPath + "/" + jwksCAKey},
		corev1.EnvVar{Name: "HYPERFLEET_SWEEPER_IDENTITY", Value: "system:serviceaccount:" + c.Namespace + ":" + ResourceName + "-sweeper"})
	probe := func(path string, initialDelay, period, timeout int32) *corev1.Probe {
		return &corev1.Probe{
			ProbeHandler:        corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: path, Port: intstr.FromString(healthPortName)}},
			InitialDelaySeconds: initialDelay,
			PeriodSeconds:       period,
			TimeoutSeconds:      timeout,
			FailureThreshold:    3,
		}
	}
	dep := &appsv1.Deployment{
		TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
		ObjectMeta: id.ObjectMeta(ResourceName, c.Namespace),
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To[int32](1),
			Selector: &metav1.LabelSelector{MatchLabels: id.SelectorLabels()},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: id.Labels()},
				Spec: corev1.PodSpec{
					ServiceAccountName:            ResourceName,
					AutomountServiceAccountToken:  ptr.To(false),
					TerminationGracePeriodSeconds: ptr.To[int64](70),
					SecurityContext:               &corev1.PodSecurityContext{RunAsNonRoot: ptr.To(true)},
					InitContainers: []corev1.Container{{
						Name:            migrateCommand,
						Image:           c.Image,
						ImagePullPolicy: corev1.PullAlways,
						Args:            []string{migrateCommand},
						Env:             databaseEnv(migrationSecret),
						Resources:       resources(),
						SecurityContext: security(),
						VolumeMounts: []corev1.VolumeMount{
							{Name: migrationDBVolume, MountPath: dbMountPath, ReadOnly: true},
							{Name: tmpVolume, MountPath: "/tmp"},
						},
					}},
					Containers: []corev1.Container{{
						Name:            serveCommand,
						Image:           c.Image,
						ImagePullPolicy: corev1.PullAlways,
						Args:            []string{serveCommand},
						Env:             runtimeEnv,
						Ports: []corev1.ContainerPort{
							{Name: apiPortName, ContainerPort: apiPort},
							{Name: healthPortName, ContainerPort: healthPort},
							{Name: metricsPortName, ContainerPort: metricsPort},
						},
						LivenessProbe:   probe("/healthz", 15, 20, 5),
						ReadinessProbe:  probe("/readyz", 5, 10, 3),
						Resources:       resources(),
						SecurityContext: security(),
						VolumeMounts: []corev1.VolumeMount{
							{Name: runtimeDBVolume, MountPath: dbMountPath, ReadOnly: true},
							{Name: jwksVolume, MountPath: jwksMountPath, ReadOnly: true},
							{Name: tmpVolume, MountPath: "/tmp"},
						},
					}},
					Volumes: []corev1.Volume{
						secretKeyVolume(migrationDBVolume, migrationSecret, dbCAKey),
						secretKeyVolume(runtimeDBVolume, runtimeSecret, dbCAKey),
						secretKeyVolume(jwksVolume, jwksCASecretName, jwksCAKey),
						{Name: tmpVolume, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
					},
				},
			},
		},
	}
	service := &corev1.Service{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Service"},
		ObjectMeta: id.ObjectMeta(ResourceName, c.Namespace),
		Spec: corev1.ServiceSpec{
			Selector: id.SelectorLabels(),
			Ports: []corev1.ServicePort{
				{Name: apiPortName, Port: apiPort, TargetPort: intstr.FromString(apiPortName)},
				{Name: healthPortName, Port: healthPort, TargetPort: intstr.FromString(healthPortName)},
				{Name: metricsPortName, Port: metricsPort, TargetPort: intstr.FromString(metricsPortName)},
			},
		},
	}
	sa := &corev1.ServiceAccount{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ServiceAccount"},
		ObjectMeta: id.ObjectMeta(ResourceName, c.Namespace),
	}
	return []client.Object{sa, service, dep}, nil
}

func secretKeyVolume(name, secret, key string) corev1.Volume {
	return corev1.Volume{
		Name: name,
		VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
			SecretName: secret,
			Items:      []corev1.KeyToPath{{Key: key, Path: key}},
		}},
	}
}

func (c *Component) Conditions(_ context.Context, _ *hyperfleetv1alpha1.HyperFleetConfig, applied []client.Object) ([]metav1.Condition, error) {
	available := metav1.Condition{
		Type:    hyperfleetv1alpha1.ConditionAvailable,
		Status:  metav1.ConditionFalse,
		Reason:  hyperfleetv1alpha1.ReasonDeploymentUnavailable,
		Message: "the Desire Store Deployment has no available replicas",
	}
	progressing := metav1.Condition{
		Type:    hyperfleetv1alpha1.ConditionProgressing,
		Status:  metav1.ConditionTrue,
		Reason:  hyperfleetv1alpha1.ReasonRolloutInProgress,
		Message: "the Desire Store Deployment rollout has not completed",
	}
	var deployment *appsv1.Deployment
	for _, obj := range applied {
		dep, ok := obj.(*appsv1.Deployment)
		if !ok || dep.Name != ResourceName {
			continue
		}
		deployment = dep
		desired := int32(1)
		if dep.Spec.Replicas != nil {
			desired = *dep.Spec.Replicas
		}
		if dep.Status.AvailableReplicas >= desired {
			available.Status = metav1.ConditionTrue
			available.Reason = hyperfleetv1alpha1.ReasonDeploymentAvailable
			available.Message = "the Desire Store Deployment is available"
		} else if dep.Status.AvailableReplicas > 0 {
			available.Reason = hyperfleetv1alpha1.ReasonDeploymentNotReady
			available.Message = "the Desire Store Deployment is not fully available"
		}
		if component.IsProgressDeadlineExceeded(dep) {
			progressing.Status = metav1.ConditionFalse
			progressing.Reason = hyperfleetv1alpha1.ReasonProgressDeadlineExceeded
			progressing.Message = component.ProgressDeadlineExceededMessage("Desire Store")
		} else if dep.Status.ObservedGeneration >= dep.Generation && dep.Status.UpdatedReplicas >= desired &&
			dep.Status.Replicas == dep.Status.UpdatedReplicas && dep.Status.AvailableReplicas >= dep.Status.UpdatedReplicas {
			progressing.Status = metav1.ConditionFalse
			progressing.Reason = hyperfleetv1alpha1.ReasonRolloutComplete
			progressing.Message = "the Desire Store Deployment rollout is complete"
		}
		break
	}
	return []metav1.Condition{available, progressing, component.DegradedCondition(deployment, "Desire Store")}, nil
}
