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
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"maps"
	"math/big"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
)

func TestVerifyGatewayServingTLS(t *testing.T) {
	const host = "hyperfleet-api.hyperfleet-system.svc"
	ca, caKey, caPEM := certificate(t, nil, nil, "")
	_, _, wrongCA := certificate(t, nil, nil, "")
	_, key, leafPEM := certificate(t, ca, caKey, host)
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("marshal serving key: %v", err)
	}
	data := map[string][]byte{
		corev1.TLSCertKey:       leafPEM,
		corev1.TLSPrivateKeyKey: pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}),
	}
	noKey := maps.Clone(data)
	delete(noKey, corev1.TLSPrivateKeyKey)
	for _, tt := range []struct {
		name    string
		data    map[string][]byte
		ca      []byte
		host    string
		wantErr string
	}{
		{name: "valid certificate", data: data, ca: caPEM, host: host},
		{name: "wrong CA", data: data, ca: wrongCA, host: host, wantErr: "unknown authority"},
		{name: "wrong DNS name", data: data, ca: caPEM, host: "other.hyperfleet-system.svc", wantErr: "certificate is valid for"},
		{name: "missing CA", data: data, host: host, wantErr: "usable PEM CA certificates"},
		{name: "missing private key", data: noKey, ca: caPEM, host: host, wantErr: "matching TLS certificate and private key"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := verifyServingTLS(tt.data, tt.ca, tt.host)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("verify serving TLS: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("expected TLS failure containing %q, got %v", tt.wantErr, err)
			}
		})
	}
}

func certificate(t *testing.T, issuer *x509.Certificate, issuerKey *ecdsa.PrivateKey, host string) (*x509.Certificate, *ecdsa.PrivateKey, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate certificate key: %v", err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		BasicConstraintsValid: true,
	}
	if issuer == nil {
		template.IsCA = true
		template.KeyUsage = x509.KeyUsageCertSign
		issuer, issuerKey = template, key
	} else {
		template.DNSNames = []string{host}
		template.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
	}
	der, err := x509.CreateCertificate(rand.Reader, template, issuer, &key.PublicKey, issuerKey)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse certificate: %v", err)
	}
	return cert, key, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}
