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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

// discoveryPath is the OIDC well-known path Authorino probes when it builds
// the verifier for an identity provider (v0.28 jwt.go). A wrong issuer URL
// that passes CR validation fails only here — Authorino logs the failed
// discovery and still reports the AuthConfig Ready=True — so the operator
// must probe discovery itself to surface the story's invalid-issuer case
// (HYPERFLEET-1537).
const discoveryPath = "/.well-known/openid-configuration"

// discoveryTimeout bounds one issuer probe; the re-land's controller-side
// Conditions() calls CheckIssuerDiscovery per identity provider, so a hung
// endpoint must not stall the reconcile loop indefinitely.
const discoveryTimeout = 10 * time.Second

// maxDiscoveryBody bounds the discovery document while reading (not via
// Content-Length, which the server controls).
const maxDiscoveryBody = 1 << 20 // 1 MiB

// CheckIssuerDiscovery fetches the issuer's OIDC discovery document and
// checks the contract Authorino itself enforces via oidc.NewProvider: the
// document is reachable, parses as JSON, and its "issuer" matches the
// configured issuer. The caller supplies the identity providers from
// spec.authentication; this is cluster/network I/O and therefore belongs in
// the controller, not in Render or the pure evaluators (component pattern).
// A nil client gets discoveryTimeout.
//
// Until the gateway re-lands, this helper has no callers, like the
// evaluators; unit tests cover it with httptest servers.
func CheckIssuerDiscovery(ctx context.Context, issuer string, client *http.Client) error {
	if client == nil {
		client = &http.Client{Timeout: discoveryTimeout}
	}

	// The errors below echo the URL, and a parse error quotes its input, so
	// reject userinfo upfront and never echo the parse error: credentials
	// must not leak into conditions or logs.
	parsed, err := url.Parse(issuer)
	if err != nil {
		return errors.New("invalid issuer URL")
	}
	if parsed.User != nil {
		return errors.New("issuer URL must not contain userinfo")
	}

	// Concatenation preserves the issuer's escaping exactly (re-encoding via
	// url.URL would rewrite characters such as %2F).
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, issuer+discoveryPath, nil)
	if err != nil {
		return fmt.Errorf("build discovery request for %s: %w", issuer, err)
	}

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("OIDC discovery for issuer %s failed: %w", issuer, err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxDiscoveryBody+1))
	if err != nil {
		return fmt.Errorf("reading OIDC discovery document for issuer %s: %w", issuer, err)
	}
	if len(body) > maxDiscoveryBody {
		return fmt.Errorf("OIDC discovery document for issuer %s exceeds %d bytes", issuer, maxDiscoveryBody)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("OIDC discovery for issuer %s returned HTTP %d", issuer, resp.StatusCode)
	}

	var doc struct {
		Issuer string `json:"issuer"`
	}
	// Unmarshal (unlike a Decoder) rejects trailing garbage while accepting
	// trailing whitespace.
	if err := json.Unmarshal(body, &doc); err != nil {
		return fmt.Errorf("OIDC discovery document for issuer %s is not valid JSON: %w", issuer, err)
	}
	if doc.Issuer != issuer {
		return fmt.Errorf("OIDC discovery document for issuer %s advertises issuer %q", issuer, doc.Issuer)
	}
	return nil
}
