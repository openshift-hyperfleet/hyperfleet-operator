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

//nolint:goconst // Rendered maps mirror the prerequisite CRDs.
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
	DefaultAuthorinoImage = "quay.io/kuadrant/authorino@sha256:7cd154fd67782980cdfc4d38e26778371344ffd77bf230ca884cebac96b4b8c1"
	DefaultEnvoyImage     = "docker.io/envoyproxy/envoy@sha256:1cac8b3a2f72d5a0918f54d7b49e68aae0b0ba325c2d50c8a9a3fff7a4d1f994"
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
	Certificates                        []client.Object
	Proxy                               []client.Object
	Authorino, AuthConfig               client.Object
	AuthorizationTLS, BackendTLS, Route client.Object
	AccessPolicies                      []client.Object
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
		Certificates:     c.certificates(name, tls == nil),
		Proxy:            c.proxy(name),
		Authorino:        c.authorino(name),
		AccessPolicies:   RenderAccessPolicies(name, c.Namespace),
		AuthorizationTLS: c.backendTLS(name, authorinoService, "authorization", CAName),
		BackendTLS:       c.backendTLS(name, c.APIService, "api", ca),
		Route:            c.route(name),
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
			"provider": map[string]any{"type": "Kubernetes", "kubernetes": map[string]any{
				"envoyService": map[string]any{"name": gatewayServiceName, "type": "ClusterIP"},
				"envoyDeployment": map[string]any{"name": gatewayServiceName, "replicas": int64(1),
					"container": map[string]any{"image": image}},
			}},
			"telemetry": map[string]any{"accessLog": map[string]any{"settings": []any{map[string]any{
				"format": map[string]any{"type": "Text", "text": "%DOWNSTREAM_REMOTE_ADDRESS_WITHOUT_PORT% %REQ(:METHOD)% %REQ_WITHOUT_QUERY(:PATH)% %RESPONSE_CODE% %RESPONSE_CODE_DETAILS%\n"},
				"sinks":  []any{map[string]any{"type": "File", "file": map[string]any{"path": "/dev/stdout"}}},
			}}}},
		}),
		c.object(instance, gatewayGroup, "v1", "Gateway", gatewayServiceName, map[string]any{
			"gatewayClassName": ClassName,
			"infrastructure": map[string]any{"parametersRef": map[string]any{
				"group": envoyGroup, "kind": "EnvoyProxy", "name": gatewayServiceName,
			}},
			"listeners": []any{map[string]any{
				"name": listenerHTTPS, "port": int64(443), "protocol": "HTTPS",
				"tls":           map[string]any{"mode": "Terminate", "certificateRefs": []any{map[string]any{"name": listenerTLSName}}},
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
		return map[string]any{"tls": map[string]any{"enabled": true, "certSecretRef": map[string]any{"name": secret}}}
	}
	return c.object(instance, "operator.authorino.kuadrant.io", "v1beta1", "Authorino", AuthorinoName, map[string]any{
		"image": image, "clusterWide": false, "authConfigLabelSelectors": generalGatewaySelector + "=" + generalGatewayLabel,
		"listener": tls(authorizationTLS), "oidcServer": tls(oidcTLS),
	})
}

func (c Component) backendTLS(instance, service, suffix, ca string) client.Object {
	return c.object(instance, gatewayGroup, "v1", "BackendTLSPolicy", gatewayServiceName+"-"+suffix, map[string]any{
		"targetRefs": []any{map[string]any{"group": "", "kind": "Service", "name": service}},
		"validation": map[string]any{"hostname": dnsName(service, c.Namespace),
			"caCertificateRefs": []any{map[string]any{"group": "", "kind": "ConfigMap", "name": ca}}},
	})
}

func (c Component) route(instance string) client.Object {
	return c.object(instance, gatewayGroup, "v1", "HTTPRoute", gatewayServiceName, map[string]any{
		"parentRefs": []any{map[string]any{"name": gatewayServiceName, "sectionName": listenerHTTPS}},
		"rules": []any{map[string]any{
			"backendRefs": []any{map[string]any{"name": c.APIService, "port": c.APIPort}},
		}},
	})
}

func (c Component) certificates(instance string, generatedAPI bool) []client.Object {
	issuer := func(name string, spec map[string]any) client.Object {
		return c.object(instance, certGroup, "v1", "Issuer", name, spec)
	}
	cert := func(name, issuer string, extra map[string]any) client.Object {
		extra["secretName"] = name
		extra["issuerRef"] = map[string]any{"name": issuer, "kind": "Issuer", "group": certGroup}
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
