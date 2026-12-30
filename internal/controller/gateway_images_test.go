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
	"strings"
	"testing"
)

func TestValidateGatewayImageOverrides(t *testing.T) {
	tests := []struct {
		name      string
		authorino string
		envoy     string
		wantErr   string
	}{
		{
			name:      "empty overrides fall back to the shipped digest defaults",
			authorino: "",
			envoy:     "",
		},
		{
			name:      "qualified digest references are accepted",
			authorino: "quay.io/kuadrant/authorino@sha256:7cd154fd67782980cdfc4d38e26778371344ffd77bf230ca884cebac96b4b8c1",
			envoy:     "registry.redhat.io/openshift-service-mesh/istio-proxyv2-rhel9@sha256:ae0042b86a8eb4cbf5c784f24a4ddebfff23e69e972f812aa31f30e800f68954",
		},
		{
			name:      "mirrored digest references are accepted",
			authorino: "mirror.example.com/kuadrant/authorino@sha256:7cd154fd67782980cdfc4d38e26778371344ffd77bf230ca884cebac96b4b8c1",
			envoy:     "",
		},
		{
			name:      "registry with port is accepted",
			authorino: "localhost:5000/authorino@sha256:7cd154fd67782980cdfc4d38e26778371344ffd77bf230ca884cebac96b4b8c1",
			envoy:     "",
		},
		{
			name:      "single-label registry host with port is accepted",
			authorino: "registry:5000/kuadrant/authorino@sha256:7cd154fd67782980cdfc4d38e26778371344ffd77bf230ca884cebac96b4b8c1",
			envoy:     "",
		},
		{
			name:      "host with a trailing dot is rejected",
			authorino: "quay.io./kuadrant/authorino@sha256:7cd154fd67782980cdfc4d38e26778371344ffd77bf230ca884cebac96b4b8c1",
			envoy:     "",
			wantErr:   gatewayAuthorinoImageEnv,
		},
		{
			name:      "repository segment with a doubled separator is rejected",
			authorino: "quay.io/kuadrant../authorino@sha256:7cd154fd67782980cdfc4d38e26778371344ffd77bf230ca884cebac96b4b8c1",
			envoy:     "",
			wantErr:   gatewayAuthorinoImageEnv,
		},
		{
			name:      "tag-only reference is rejected",
			authorino: "quay.io/kuadrant/authorino:v0.28.0",
			envoy:     "",
			wantErr:   gatewayAuthorinoImageEnv,
		},
		{
			name:      "unqualified repository is rejected",
			authorino: "",
			envoy:     "envoyproxy/envoy@sha256:1cac8b3a2f72d5a0918f54d7b49e68aae0b0ba325c2d50c8a9a3fff7a4d1f994",
			wantErr:   gatewayEnvoyImageEnv,
		},
		{
			name:      "short digest is rejected",
			authorino: "quay.io/kuadrant/authorino@sha256:7cd154fd",
			envoy:     "",
			wantErr:   gatewayAuthorinoImageEnv,
		},
		{
			name:      "non-sha256 digest is rejected",
			authorino: "quay.io/kuadrant/authorino@sha512:7cd154fd67782980cdfc4d38e26778371344ffd77bf230ca884cebac96b4b8c1",
			envoy:     "",
			wantErr:   gatewayAuthorinoImageEnv,
		},
		{
			name:      "local build without registry host is rejected",
			authorino: "localhost/authorino:dev",
			envoy:     "",
			wantErr:   gatewayAuthorinoImageEnv,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateGatewayImageOverrides(tt.authorino, tt.envoy)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("expected an error")
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error %q does not name %q", err, tt.wantErr)
			}
			if !strings.Contains(err.Error(), "HYPERFLEET_GATEWAY_ALLOW_UNPINNED_IMAGES") {
				t.Fatalf("error %q does not mention the development opt-in", err)
			}
		})
	}
}
