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

package gateway

import (
	"fmt"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	hyperfleetv1alpha1 "github.com/openshift-hyperfleet/hyperfleet-operator/api/v1alpha1"
	"github.com/openshift-hyperfleet/hyperfleet-operator/internal/component"
)

const (
	Name                  = "gateway"
	ClassName             = "hyperfleet"
	ControllerName        = "gateway.envoyproxy.io/gatewayclass-controller"
	CAName                = "hyperfleet-gateway-ca"
	CAKey                 = "ca.crt"
	APITLSName            = "hyperfleet-gateway-api-tls"
	listenerTLSName       = "hyperfleet-gateway-listener-tls"
	authorizationTLS      = "hyperfleet-gateway-authz-tls"
	oidcTLS               = "hyperfleet-gateway-oidc-tls"
	selfSignedName        = "hyperfleet-gateway-selfsigned"
	authorinoOIDC         = AuthorinoName + "-authorino-oidc"
	certGroup             = "cert-manager.io"
	fieldName             = "name"
	fieldKind             = "kind"
	fieldType             = "type"
	fieldGroup            = "group"
	fieldPort             = "port"
	fieldTLS              = "tls"
	backendKind           = "Backend"
	authorizationBackend  = "authorization"
	apiBackend            = "api"
	DefaultAuthorinoImage = "registry.redhat.io/rhcl-1/authorino-rhel9@sha256:fb72464b7c88f036afad7667ccdbe7a465919a5722f492e7da3598399ac13c16"
	DefaultEnvoyImage     = "registry.redhat.io/openshift-service-mesh/istio-proxyv2-rhel9@sha256:ae0042b86a8eb4cbf5c784f24a4ddebfff23e69e972f812aa31f30e800f68954"
)

// WristbandSigningKeySecretName is the operator-managed RSA Secret that signs
// the general gateway's wristbands; the reconciler provisions it and the
// shared AuthConfig renderer lists it.
const WristbandSigningKeySecretName = "hyperfleet-wristband-signing-key"

type Component struct {
	Namespace, APIService      string
	APIPort                    int64
	AuthorinoImage, EnvoyImage string
	MachineSAs                 []string
}

// Operands groups objects by readiness dependency, not just apply order. The
// controller keeps the route unpublished until the other stages are ready.
type Operands struct {
	Certificates                     []client.Object
	Proxy                            []client.Object
	Authorino, AuthConfig            client.Object
	AuthorizationBackend, APIBackend client.Object
	Route                            client.Object
	AccessPolicies                   []client.Object
}

func URL(namespace string) string {
	return "https://" + dnsName(gatewayServiceName, namespace) + ":443"
}
func APIHostname(service, namespace string) string { return dnsName(service, namespace) }
func dnsName(name, namespace string) string        { return fmt.Sprintf("%s.%s.svc", name, namespace) }

func (c Component) Render(cr *hyperfleetv1alpha1.HyperFleetConfig) (Operands, error) {
	host := ""
	if cr.Spec.Gateway != nil {
		host = cr.Spec.Gateway.PublicHostname
	}
	auth, err := RenderGeneralAuthConfig(cr, c.Namespace, host, c.MachineSAs)
	if err != nil {
		return Operands{}, err
	}
	o := c.render(cr.Name, cr.Spec.API.TLS)
	o.AuthConfig = auth
	return o, nil
}

func (c Component) render(name string, tls *hyperfleetv1alpha1.TLSSpec) Operands {
	ca := CAName
	if tls != nil {
		ca = tls.CAConfigMapName
	}
	return Operands{
		Certificates:         c.certificates(name, tls == nil),
		Proxy:                c.proxy(name),
		Authorino:            c.authorino(name),
		AccessPolicies:       RenderAccessPolicies(name, c.Namespace),
		AuthorizationBackend: c.backend(name, authorinoService, authorizationBackend, CAName, authorinoGRPCPort),
		APIBackend:           c.backend(name, c.APIService, apiBackend, ca, c.APIPort),
		Route:                c.route(name),
	}
}

func (c Component) Identities(name string) Operands {
	o := c.render(name, nil)
	o.AuthConfig = c.object(name, "authorino.kuadrant.io", "v1beta3", "AuthConfig", AuthConfigName, nil)
	return o
}

func (c Component) object(instance, group, version, kind, name string, spec map[string]any) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	if spec != nil {
		obj.Object = map[string]any{"spec": spec}
	}
	obj.SetGroupVersionKind(schema.GroupVersionKind{Group: group, Version: version, Kind: kind})
	obj.SetName(name)
	obj.SetNamespace(c.Namespace)
	obj.SetLabels(component.Identity{Name: gatewayServiceName, Instance: instance, Component: Name}.Labels())
	return obj
}

func (c Component) proxy(instance string) []client.Object {
	image := c.EnvoyImage
	if image == "" {
		image = DefaultEnvoyImage
	}
	return []client.Object{
		c.object(instance, envoyGroup, "v1alpha1", "EnvoyProxy", gatewayServiceName, map[string]any{
			"provider": map[string]any{fieldType: "Kubernetes", "kubernetes": map[string]any{
				"envoyService": map[string]any{fieldName: gatewayServiceName, fieldType: "ClusterIP"},
				"envoyDeployment": map[string]any{fieldName: gatewayServiceName, "replicas": int64(1),
					"container": map[string]any{"image": image}},
			}},
			"telemetry": map[string]any{"accessLog": map[string]any{"settings": []any{map[string]any{
				"format": map[string]any{fieldType: "Text", "text": "%DOWNSTREAM_REMOTE_ADDRESS_WITHOUT_PORT% %REQ(:METHOD)% %REQ_WITHOUT_QUERY(:PATH)% %RESPONSE_CODE% %RESPONSE_CODE_DETAILS%\n"},
				"sinks":  []any{map[string]any{fieldType: "File", "file": map[string]any{"path": "/dev/stdout"}}},
			}}}},
		}),
		c.object(instance, gatewayGroup, "v1", "Gateway", gatewayServiceName, map[string]any{
			"gatewayClassName": ClassName,
			"infrastructure": map[string]any{"parametersRef": map[string]any{
				fieldGroup: envoyGroup, fieldKind: "EnvoyProxy", fieldName: gatewayServiceName,
			}},
			"listeners": []any{map[string]any{
				fieldName: listenerHTTPS, fieldPort: int64(443), "protocol": "HTTPS",
				fieldTLS:        map[string]any{"mode": "Terminate", "certificateRefs": []any{map[string]any{fieldName: listenerTLSName}}},
				"allowedRoutes": map[string]any{"namespaces": map[string]any{"from": "Same"}},
			}},
		}),
	}
}

func (c Component) authorino(instance string) client.Object {
	image := c.AuthorinoImage
	if image == "" {
		image = DefaultAuthorinoImage
	}
	tls := func(secret string) map[string]any {
		return map[string]any{fieldTLS: map[string]any{"enabled": true, "certSecretRef": map[string]any{fieldName: secret}}}
	}
	return c.object(instance, "operator.authorino.kuadrant.io", "v1beta1", "Authorino", AuthorinoName, map[string]any{
		"image": image, "clusterWide": false, "authConfigLabelSelectors": generalGatewaySelector + "=" + generalGatewayLabel,
		"listener": tls(authorizationTLS), "oidcServer": tls(oidcTLS),
	})
}

// backend uses Envoy Gateway's Backend instead of BackendTLSPolicy, which the
// Gateway API CRDs of OpenShift 4.20 and 4.21 do not have. Envoy also checks
// the certificate's DNS name against sni.
func (c Component) backend(instance, service, suffix, ca string, port int64) client.Object {
	host := dnsName(service, c.Namespace)
	return c.object(instance, envoyGroup, "v1alpha1", backendKind, gatewayServiceName+"-"+suffix, map[string]any{
		"endpoints": []any{map[string]any{"fqdn": map[string]any{"hostname": host, fieldPort: port}}},
		fieldTLS: map[string]any{"sni": host,
			"caCertificateRefs": []any{map[string]any{fieldGroup: "", fieldKind: "ConfigMap", fieldName: ca}}},
	})
}

func backendRef(suffix string) map[string]any {
	return map[string]any{fieldGroup: envoyGroup, fieldKind: backendKind, fieldName: gatewayServiceName + "-" + suffix}
}

func (c Component) route(instance string) client.Object {
	return c.object(instance, gatewayGroup, "v1", "HTTPRoute", gatewayServiceName, map[string]any{
		"parentRefs": []any{map[string]any{fieldName: gatewayServiceName, "sectionName": listenerHTTPS}},
		"rules": []any{map[string]any{
			"backendRefs": []any{backendRef(apiBackend)},
		}},
	})
}

func (c Component) certificates(instance string, generatedAPI bool) []client.Object {
	issuer := func(name string, spec map[string]any) client.Object {
		return c.object(instance, certGroup, "v1", "Issuer", name, spec)
	}
	cert := func(name, issuer string, extra map[string]any) client.Object {
		extra["secretName"] = name
		extra["issuerRef"] = map[string]any{fieldName: issuer, fieldKind: "Issuer", fieldGroup: certGroup}
		return c.object(instance, certGroup, "v1", "Certificate", name, extra)
	}
	leaf := func(name, service string) client.Object {
		host := dnsName(service, c.Namespace)
		return cert(name, CAName, map[string]any{"dnsNames": []any{host, host + ".cluster.local"},
			"privateKey": map[string]any{"rotationPolicy": "Always"}})
	}
	objs := []client.Object{
		issuer(selfSignedName, map[string]any{"selfSigned": map[string]any{}}),
		cert(CAName, selfSignedName, map[string]any{
			"isCA": true, "commonName": "HyperFleet Gateway Root CA", "duration": "87600h",
			"privateKey": map[string]any{"algorithm": "RSA", "rotationPolicy": "Never", "size": int64(4096)},
		}),
		issuer(CAName, map[string]any{"ca": map[string]any{"secretName": CAName}}),
		leaf(listenerTLSName, gatewayServiceName), leaf(authorizationTLS, authorinoService), leaf(oidcTLS, authorinoOIDC),
	}
	if generatedAPI {
		objs = append(objs, leaf(APITLSName, c.APIService))
	}
	return objs
}
