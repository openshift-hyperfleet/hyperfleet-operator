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
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	. "github.com/onsi/gomega"
)

func writeBody(t *testing.T, w http.ResponseWriter, body string) {
	t.Helper()
	if _, err := w.Write([]byte(body)); err != nil {
		t.Errorf("write response body: %v", err)
	}
}

func discoveryServer(t *testing.T, status int, body string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != discoveryPath {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(status)
		writeBody(t, w, body)
	}))
	t.Cleanup(server.Close)
	return server
}

func discoveryDoc(issuer string) string {
	return `{"issuer": "` + issuer + `"}`
}

// A working OIDC provider passes: reachable discovery document whose
// advertised issuer matches.
func TestCheckIssuerDiscoveryOK(t *testing.T) {
	g := NewWithT(t)

	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != discoveryPath {
			http.NotFound(w, r)
			return
		}
		writeBody(t, w, discoveryDoc(server.URL))
	}))
	t.Cleanup(server.Close)

	err := CheckIssuerDiscovery(context.Background(), server.URL, nil)
	g.Expect(err).NotTo(HaveOccurred())
}

// Guards the URL construction: the issuer's original escaping (e.g. an
// encoded slash, %2F) must survive into the discovery request.
func TestCheckIssuerDiscoveryPreservesEscapedPath(t *testing.T) {
	g := NewWithT(t)

	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.RequestURI, "%2F") {
			http.NotFound(w, r)
			return
		}
		writeBody(t, w, discoveryDoc(server.URL+"/tenant%2Forg"))
	}))
	t.Cleanup(server.Close)

	err := CheckIssuerDiscovery(context.Background(), server.URL+"/tenant%2Forg", nil)
	g.Expect(err).NotTo(HaveOccurred())
}

// Trailing whitespace after the JSON object is accepted.
func TestCheckIssuerDiscoveryTrailingWhitespace(t *testing.T) {
	g := NewWithT(t)

	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != discoveryPath {
			http.NotFound(w, r)
			return
		}
		writeBody(t, w, discoveryDoc(server.URL)+"\n\t ")
	}))
	t.Cleanup(server.Close)

	err := CheckIssuerDiscovery(context.Background(), server.URL, nil)
	g.Expect(err).NotTo(HaveOccurred())
}

// Non-whitespace content after the JSON object is rejected.
func TestCheckIssuerDiscoveryTrailingGarbage(t *testing.T) {
	g := NewWithT(t)

	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != discoveryPath {
			http.NotFound(w, r)
			return
		}
		writeBody(t, w, discoveryDoc(server.URL)+`{"extra": true}`)
	}))
	t.Cleanup(server.Close)

	err := CheckIssuerDiscovery(context.Background(), server.URL, nil)
	g.Expect(err).To(HaveOccurred())
	g.Expect(err.Error()).To(ContainSubstring("not valid JSON"))
}

// A body over the size limit is rejected even without Content-Length.
func TestCheckIssuerDiscoveryBodyTooLarge(t *testing.T) {
	g := NewWithT(t)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != discoveryPath {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusOK)
		// Chunked writes: no Content-Length, limit enforced while reading.
		pad := strings.Repeat(" ", 1024)
		for written := 0; written <= maxDiscoveryBody; written += len(pad) {
			writeBody(t, w, pad)
		}
	}))
	t.Cleanup(server.Close)

	err := CheckIssuerDiscovery(context.Background(), server.URL, nil)
	g.Expect(err).To(HaveOccurred())
	g.Expect(err.Error()).To(ContainSubstring("exceeds"))
}

// An issuer carrying userinfo is rejected without echoing it: error messages
// and wrapped transport errors echo the URL, so credentials must never reach
// conditions or logs.
func TestCheckIssuerDiscoveryUserinfoRejected(t *testing.T) {
	g := NewWithT(t)

	err := CheckIssuerDiscovery(context.Background(), "https://user:secret@example.com", nil)
	g.Expect(err).To(HaveOccurred())
	g.Expect(err.Error()).To(ContainSubstring("userinfo"))
	g.Expect(err.Error()).ToNot(ContainSubstring("secret"))
}

// The story's case: an issuer URL that passes CR validation but serves no
// OIDC discovery must fail the probe — Authorino only logs this and reports
// the AuthConfig Ready=True, so the operator must surface it.
func TestCheckIssuerDiscoveryMissingDocument(t *testing.T) {
	g := NewWithT(t)

	server := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(server.Close)

	err := CheckIssuerDiscovery(context.Background(), server.URL, nil)
	g.Expect(err).To(HaveOccurred())
	g.Expect(err.Error()).To(ContainSubstring("HTTP 404"))
}

// A discovery document advertising a different issuer fails: tokens would
// carry a mismatched iss.
func TestCheckIssuerDiscoveryIssuerMismatch(t *testing.T) {
	g := NewWithT(t)

	server := discoveryServer(t, http.StatusOK, discoveryDoc("https://other.example.com"))
	err := CheckIssuerDiscovery(context.Background(), server.URL, nil)
	g.Expect(err).To(HaveOccurred())
	g.Expect(err.Error()).To(ContainSubstring("advertises issuer"))
}

func TestCheckIssuerDiscoveryMalformedDocument(t *testing.T) {
	g := NewWithT(t)

	server := discoveryServer(t, http.StatusOK, "not json")
	err := CheckIssuerDiscovery(context.Background(), server.URL, nil)
	g.Expect(err).To(HaveOccurred())
	g.Expect(err.Error()).To(ContainSubstring("not valid JSON"))
}

func TestCheckIssuerDiscoveryUnreachable(t *testing.T) {
	g := NewWithT(t)

	server := httptest.NewServer(http.NotFoundHandler())
	url := server.URL
	server.Close()

	err := CheckIssuerDiscovery(context.Background(), url, nil)
	g.Expect(err).To(HaveOccurred())
	g.Expect(err.Error()).To(ContainSubstring("OIDC discovery for issuer"))
}
