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

const (
	// ResourceName is the name and component label of Desire Store resources.
	ResourceName = "desire-store"

	FleetScopedAuthConfigName = "desire-store-fleet-scoped"

	// LabelKey tells binding AuthConfigs from the fleet-scoped one, so a caller
	// can list and sweep the bindings it owns.
	LabelKey         = "hyperfleet.io/desire-store"
	LabelBinding     = "binding"
	LabelFleetScoped = "fleet-scoped"

	// AuthorinoName is the Authorino instance dedicated to Desire Store
	// AuthConfigs; its OIDC service serves the wristband JWKS.
	AuthorinoName = "authorino-ds"

	// WristbandAlgorithm is the only algorithm the Desire Store API verifies.
	// The signing Secrets must hold an ECDSA P-256 key in SEC1 PEM.
	WristbandAlgorithm = "ES256"

	wristbandAudience        = "desire-store-api"
	partitionClaim           = "hf_partition"
	tokenReviewAudience      = "hyperfleet-desire-store"
	callerClassRemoteApplier = "remote-applier"
	callerClassFleetScoped   = "fleet-scoped"
)
