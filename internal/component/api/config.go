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
	"fmt"

	"sigs.k8s.io/yaml"

	"github.com/openshift-hyperfleet/hyperfleet-operator/internal/component"
)

// This file renders the API's config.yaml from the HyperFleetConfig spec
// (HYPERFLEET-1408). The rendered document is a strict subset of the API's
// configuration surface (github.com/openshift-hyperfleet/hyperfleet-api,
// pkg/config): only the keys the operator owns are emitted; everything else
// falls back to the API's own defaults. Database credentials are delivered via a read-only
// Secret mount and HYPERFLEET_DATABASE_*_FILE env vars pointing at it (see the
// env var const block below), never written into config.yaml and never
// inlined as literal values anywhere in the pod spec.
//
// Determinism: sigs.k8s.io/yaml marshals via encoding/json and then sorts map
// keys, so a given input always produces byte-identical output. That stability
// is what makes the content-hash rollout (see the controller) meaningful and is
// asserted by the config golden/byte-stability tests.

// Filesystem layout inside the API container. The config file and any referenced
// secret material are mounted read-only under configMountPath; the paths written
// into config.yaml below must match the VolumeMounts declared in render.go.
const (
	// dbMountPath is where the database Secret is mounted, read-only, so its keys
	// surface as files the API reads via the HYPERFLEET_DATABASE_*_FILE
	// convention (HYPERFLEET-1603, api.DefaultImage v0.4.0+). Unlike TLS/JWKS this
	// mount is unconditional: spec.api.database.secretRef is required, not
	// optional.
	dbMountPath = configMountPath + "/db"
	dbVolume    = "db"
	dbSSLMode   = component.DBSSLMode

	// dbHostFilePath etc. are the five database credential keys as files, fed to
	// the API's database.{host,port,name,username,password}_file.
	dbHostFilePath     = dbMountPath + "/" + SecretKeyDBHost
	dbPortFilePath     = dbMountPath + "/" + SecretKeyDBPort
	dbNameFilePath     = dbMountPath + "/" + SecretKeyDBName
	dbUsernameFilePath = dbMountPath + "/" + SecretKeyDBUser
	dbPasswordFilePath = dbMountPath + "/" + SecretKeyDBPassword

	// tlsMountPath is where the TLS Secret (kubernetes.io/tls) is mounted when
	// spec.api.tls is set; its keys surface as files under this directory.
	tlsMountPath = configMountPath + "/tls"
	// tlsCertFilePath / tlsKeyFilePath are the standard kubernetes.io/tls keys
	// (tls.crt, tls.key) as files, fed to the API's server.tls.{cert,key}_file.
	tlsCertFilePath = tlsMountPath + "/tls.crt"
	tlsKeyFilePath  = tlsMountPath + "/tls.key"
	tlsVolume       = "tls"

	// jwksMountPath is where the JWKS Secret is mounted when a JWKS Secret
	// source is configured.
	jwksMountPath = configMountPath + "/jwks"
	// jwksFilePath is the JWKS document as a file, fed to the API's
	// jwk_cert_file. The API parses this as a JSON Web Key Set
	// (keyfunc.NewJWKSetJSON), so the Secret key is "jwks.json".
	jwksFilePath = jwksMountPath + "/" + SecretKeyJWKS
	jwksVolume   = "jwks"

	// bindAllHost is the bind address for the server, health and metrics
	// listeners. It must be 0.0.0.0 (not localhost) so the kubelet can reach the
	// health/readiness endpoints and the metrics scraper can reach metrics from
	// outside the pod's loopback.
	bindAllHost = "0.0.0.0"
)

// Secret data keys consumed by the API through its mounted Secrets.
const (
	// Database credential keys (spec.api.database.secretRef). Note the API
	// consumes db.user as HYPERFLEET_DATABASE_USERNAME — the Secret key and the
	// env var name intentionally differ (matching the API Helm chart).
	SecretKeyDBHost     = component.DBSecretKeyHost
	SecretKeyDBPort     = component.DBSecretKeyPort
	SecretKeyDBName     = component.DBSecretKeyName
	SecretKeyDBUser     = component.DBSecretKeyUser
	SecretKeyDBPassword = component.DBSecretKeyPassword
	SecretKeyDBCA       = component.DBSecretKeyCA

	// TLS keys (spec.api.tls.secretRef), a kubernetes.io/tls Secret.
	SecretKeyTLSCert = "tls.crt"
	SecretKeyTLSKey  = "tls.key"

	// JWKS key (component-internal JWT Secret); a JSON Web Key Set document.
	SecretKeyJWKS = "jwks.json"
)

// Database credential environment variable names, following the HyperFleet
// Configuration Standard (HYPERFLEET_<SECTION>_<KEY>). These are the *_FILE
// variant (HYPERFLEET-1603, api.DefaultImage v0.4.0+): the database Secret is
// mounted read-only (dbMountPath) and each var points at the mounted file
// rather than carrying a value, per ResolveFileOverrides in hyperfleet-api's
// pkg/config/db.go. This — not the plain (non-_FILE) env vars — is what the
// 1408 acceptance criteria and the Configuration Standard mean by "using the
// file-based secret convention, with no credentials inlined in the ConfigMap
// or environment variables": the pod spec carries only a Secret name and a
// file path, never a credential value, matching how TLS/JWKS are already
// delivered. v0.3.1 and earlier have no *_FILE support at all — see
// api.DefaultImage's comment before ever pointing this wiring at an older tag.
const (
	// envConfig points the API at the mounted config file (configFilePath). It is
	// a named constant alongside the database env vars so the single source of
	// truth is shared between render.go and its tests.
	envConfig = "HYPERFLEET_CONFIG"

	envDBHostFile     = "HYPERFLEET_DATABASE_HOST_FILE"
	envDBPortFile     = "HYPERFLEET_DATABASE_PORT_FILE"
	envDBNameFile     = "HYPERFLEET_DATABASE_NAME_FILE"
	envDBUsernameFile = "HYPERFLEET_DATABASE_USERNAME_FILE"
	envDBPasswordFile = "HYPERFLEET_DATABASE_PASSWORD_FILE"
)

// configHeader is prepended to the marshaled YAML. It is a fixed string so it
// does not affect determinism, and it makes the ConfigMap self-describing for
// anyone who inspects it in-cluster.
const configHeader = `# HyperFleet API configuration — rendered by hyperfleet-operator from the
# HyperFleetConfig spec (HYPERFLEET-1408). Managed resource: manual edits are
# overwritten on the next reconcile.
`

// EntityDescriptor is the operator-side mirror of the API's
// registry.EntityDescriptor (github.com/openshift-hyperfleet/hyperfleet-api,
// pkg/registry). It is duplicated rather than imported to avoid taking a
// dependency on the API module for a handful of config keys; the json tags below
// must match the API's so the rendered YAML deserializes there. The entity set
// is bundle-specific and supplied by internal/bundle.
type EntityDescriptor struct {
	Kind              string   `json:"kind"`
	Plural            string   `json:"plural"`
	ParentKind        string   `json:"parent_kind,omitempty"`
	SpecSchemaName    string   `json:"spec_schema_name,omitempty"`
	OnParentDelete    string   `json:"on_parent_delete,omitempty"`
	RequiredAdapters  []string `json:"required_adapters,omitempty"`
	NameMinLen        int      `json:"name_min_len,omitempty"`
	NameMaxLen        int      `json:"name_max_len,omitempty"`
	RequireSpecSchema bool     `json:"require_spec_schema,omitempty"`
}

// configInput carries everything renderConfig needs, already resolved by the
// caller (Render). JWKS source is pre-resolved to at most one of a URL or a
// file path.
type configInput struct {
	// JWTEnabled toggles server.jwt.enabled and whether an issuer config is
	// emitted.
	JWTEnabled bool
	// Issuer and Audience populate the JWT issuer config when JWT is enabled.
	Issuer   string
	Audience string
	// JWKCertURL / JWKCertFile are mutually exclusive; exactly one is non-empty
	// when JWT is enabled.
	JWKCertURL  string
	JWKCertFile string
	// TLSEnabled emits the server.tls block pointing at the mounted cert/key.
	TLSEnabled bool
	// Entities is the bundle-specific entity registration list.
	Entities []EntityDescriptor
}

// apiConfig and its nested types are the operator-owned subset of the API's
// ApplicationConfig. Fields are pointers/omitempty where "absent" must mean
// "fall back to the API default" rather than "explicit zero value".
type apiConfig struct {
	Database databaseConfig     `json:"database"`
	Server   serverConfig       `json:"server"`
	Health   endpointConfig     `json:"health"`
	Metrics  endpointConfig     `json:"metrics"`
	Entities []EntityDescriptor `json:"entities,omitempty"`
}

type databaseConfig struct {
	SSL databaseSSLConfig `json:"ssl"`
}

type databaseSSLConfig struct {
	Mode         string `json:"mode"`
	RootCertFile string `json:"root_cert_file"`
}

type serverConfig struct {
	Host string     `json:"host"`
	Port int        `json:"port"`
	TLS  *tlsConfig `json:"tls,omitempty"`
	JWT  jwtConfig  `json:"jwt"`
}

type endpointConfig struct {
	Host string `json:"host"`
	Port int    `json:"port"`
}

type tlsConfig struct {
	Enabled  bool   `json:"enabled"`
	CertFile string `json:"cert_file"`
	KeyFile  string `json:"key_file"`
}

type jwtConfig struct {
	Enabled bool `json:"enabled"`
	// Configs is omitempty so a disabled config emits `jwt: {enabled: false}`
	// with no empty list, matching what the API tolerates.
	Configs []jwtIssuerConfig `json:"configs,omitempty"`
}

// jwtIssuerConfig mirrors the API's JWTIssuerConfig for the fields the operator
// sets. header, identity_claim and identity_header are intentionally omitted so
// the API applies its own defaults (identity_claim defaults to "email",
// header to "Authorization"); the CR exposes no partner intent for them.
type jwtIssuerConfig struct {
	IssuerURL   string `json:"issuer_url"`
	Audience    string `json:"audience,omitempty"`
	JWKCertURL  string `json:"jwk_cert_url,omitempty"`
	JWKCertFile string `json:"jwk_cert_file,omitempty"`
}

// renderConfig serializes the operator-owned config subset. It returns an error when JWT is enabled but no JWKS source is resolved or the issuer is empty.
func renderConfig(in configInput) (string, error) {
	cfg := apiConfig{
		Database: databaseConfig{SSL: databaseSSLConfig{Mode: dbSSLMode, RootCertFile: dbMountPath + "/" + SecretKeyDBCA}},
		Server: serverConfig{
			Host: bindAllHost,
			Port: portHTTP,
			JWT:  jwtConfig{Enabled: in.JWTEnabled},
		},
		Health:   endpointConfig{Host: bindAllHost, Port: portHealth},
		Metrics:  endpointConfig{Host: bindAllHost, Port: portMetrics},
		Entities: in.Entities,
	}

	if in.TLSEnabled {
		cfg.Server.TLS = &tlsConfig{
			Enabled:  true,
			CertFile: tlsCertFilePath,
			KeyFile:  tlsKeyFilePath,
		}
	}

	if in.JWTEnabled {
		if in.Issuer == "" {
			return "", fmt.Errorf("jwt enabled but issuer is empty")
		}
		if in.JWKCertURL == "" && in.JWKCertFile == "" {
			return "", fmt.Errorf("jwt enabled but no JWKS source resolved (neither URL nor file)")
		}
		cfg.Server.JWT.Configs = []jwtIssuerConfig{{
			IssuerURL:   in.Issuer,
			Audience:    in.Audience,
			JWKCertURL:  in.JWKCertURL,
			JWKCertFile: in.JWKCertFile,
		}}
	}

	out, err := yaml.Marshal(cfg)
	if err != nil {
		return "", fmt.Errorf("marshal api config: %w", err)
	}
	return configHeader + string(out), nil
}
