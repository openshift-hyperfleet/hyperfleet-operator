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
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	hyperfleetv1alpha1 "github.com/openshift-hyperfleet/hyperfleet-operator/api/v1alpha1"
	"github.com/openshift-hyperfleet/hyperfleet-operator/internal/apply"
	"github.com/openshift-hyperfleet/hyperfleet-operator/internal/component"
	"github.com/openshift-hyperfleet/hyperfleet-operator/internal/component/api"
	"github.com/openshift-hyperfleet/hyperfleet-operator/internal/component/gateway"
)

const (
	certKind      = "Certificate"
	signerKey     = "key.pem"
	signerKeyBits = 2048
)

func gatewayCAConfigMap(instance, ns, ca string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: (component.Identity{Name: gateway.CAName, Instance: instance, Component: gateway.Name}).ObjectMeta(gateway.CAName, ns),
		Data:       map[string]string{gateway.CAKey: ca},
	}
}

func gatewaySigningSecret(ns string) *corev1.Secret {
	return &corev1.Secret{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{Name: gateway.WristbandSigningKeySecretName, Namespace: ns}}
}

func (r *HyperFleetConfigReconciler) ensureGatewaySigner(ctx context.Context, cr *hyperfleetv1alpha1.HyperFleetConfig) error {
	secret := gatewaySigningSecret(r.OperatorNamespace)
	err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(secret), secret)
	if apierrors.IsNotFound(err) {
		key, err := rsa.GenerateKey(rand.Reader, signerKeyBits)
		if err != nil {
			return fmt.Errorf("generate wristband signer: %w", err)
		}
		secret.Data = map[string][]byte{signerKey: pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})}
		secret.Labels = (component.Identity{Name: secret.Name, Instance: cr.Name, Component: gateway.Name}).Labels()
		if err := ctrl.SetControllerReference(cr, secret, r.Scheme); err != nil {
			return fmt.Errorf("set controller reference on wristband signing Secret: %w", err)
		}
		// Create only: preserve the current key and never adopt a concurrent creation.
		if err := r.Create(ctx, secret, client.FieldOwner(apply.FieldManager)); err != nil {
			return fmt.Errorf("create wristband signing Secret: %w", err)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("read wristband signing Secret: %w", err)
	}
	if err := apply.RequireControllerOwner(cr, secret); err != nil {
		return err
	}
	block, _ := pem.Decode(secret.Data[signerKey])
	if block != nil && block.Type == "RSA PRIVATE KEY" && secret.DeletionTimestamp == nil {
		if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil && key.N.BitLen() >= signerKeyBits {
			return nil
		}
	}
	return errors.New("owned wristband signing Secret has no usable RSA key")
}

func (r *HyperFleetConfigReconciler) prepareGatewayTLS(ctx context.Context, cr *hyperfleetv1alpha1.HyperFleetConfig, o gateway.Operands) (gatewayState, error) {
	for _, obj := range o.Certificates {
		if obj.GetObjectKind().GroupVersionKind().Kind == certKind {
			if err := r.checkCertificateSecret(ctx, cr, obj); err != nil {
				return gatewayState{}, err
			}
		}
		if err := r.applyGatewayObject(ctx, cr, obj); err != nil {
			return gatewayState{}, err
		}
	}
	for _, obj := range o.Certificates {
		if !currentCondition(obj.(*unstructured.Unstructured), "Ready") {
			return gatewayPending(fmt.Sprintf("Waiting for TLS material: %s", obj.GetName())), nil
		}
	}
	caSecret := &corev1.Secret{}
	if err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: r.OperatorNamespace, Name: gateway.CAName}, caSecret); err != nil {
		return gatewayPending("Waiting for the gateway CA Secret"), client.IgnoreNotFound(err)
	}
	ca := string(caSecret.Data[corev1.TLSCertKey])
	if !x509.NewCertPool().AppendCertsFromPEM([]byte(ca)) {
		return gatewayPending("Gateway CA Secret has no usable public certificate"), nil
	}
	if err := r.applyGatewayObject(ctx, cr, gatewayCAConfigMap(cr.Name, r.OperatorNamespace, ca)); err != nil {
		return gatewayState{}, err
	}
	return r.checkAPITLS(ctx, cr, ca)
}

// cert-manager owns the generated Secrets. Refuse to create a Certificate into
// a pre-existing Secret name, or use a Secret that isn't owned by its Certificate.
func (r *HyperFleetConfigReconciler) checkCertificateSecret(ctx context.Context, cr *hyperfleetv1alpha1.HyperFleetConfig, obj client.Object) error {
	var secret corev1.Secret
	key := client.ObjectKeyFromObject(obj) // All rendered Certificates use this Secret name.
	if err := r.APIReader.Get(ctx, key, &secret); err != nil {
		return client.IgnoreNotFound(err)
	}
	cert := obj.DeepCopyObject().(client.Object)
	if err := r.APIReader.Get(ctx, key, cert); err != nil {
		if !apierrors.IsNotFound(err) {
			return err
		}
		return fmt.Errorf("waiting for deletion of certificate Secret %s, or its name is already in use", key)
	}
	owner := metav1.GetControllerOfNoCopy(cert)
	if owner != nil && owner.UID == cr.UID {
		for _, ref := range secret.OwnerReferences {
			if ref.UID == cert.GetUID() && ref.Name == cert.GetName() && ref.APIVersion == "cert-manager.io/v1" && ref.Kind == certKind {
				return nil
			}
		}
	}
	return fmt.Errorf("certificate Secret %s is not controlled by this installation's Certificate", key)
}

func (r *HyperFleetConfigReconciler) checkAPITLS(ctx context.Context, cr *hyperfleetv1alpha1.HyperFleetConfig, ca string) (gatewayState, error) {
	if cr.Spec.API.TLS != nil {
		name := cr.Spec.API.TLS.CAConfigMapName
		if name == "" || name == gateway.CAName {
			return gatewayPending("Explicit API TLS requires a separate API CA ConfigMap"), nil
		}
		var cm corev1.ConfigMap
		if err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: r.OperatorNamespace, Name: name}, &cm); err != nil {
			return gatewayPending("Waiting for the referenced API CA ConfigMap"), client.IgnoreNotFound(err)
		}
		ca = cm.Data[gateway.CAKey]
	}
	var secret corev1.Secret
	if err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: r.OperatorNamespace, Name: gatewayAPITLSSecret(cr)}, &secret); err != nil {
		return gatewayPending("Waiting for the API serving TLS Secret"), client.IgnoreNotFound(err)
	}
	if err := verifyServingTLS(secret.Data, []byte(ca), gateway.APIHostname(api.ResourceName, r.OperatorNamespace)); err != nil {
		return gatewayPending(err.Error()), nil
	}
	return gatewayState{}, nil
}

func verifyServingTLS(data map[string][]byte, ca []byte, hostname string) error {
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return errors.New("API CA ConfigMap does not contain usable PEM CA certificates")
	}
	pair, err := tls.X509KeyPair(data[corev1.TLSCertKey], data[corev1.TLSPrivateKeyKey])
	if err != nil {
		return errors.New("API serving TLS Secret does not contain a matching TLS certificate and private key")
	}
	intermediates := x509.NewCertPool()
	for _, der := range pair.Certificate[1:] {
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			return errors.New("API serving TLS Secret contains an invalid intermediate certificate")
		}
		intermediates.AddCert(cert)
	}
	if _, err := pair.Leaf.Verify(x509.VerifyOptions{DNSName: hostname, Roots: roots, Intermediates: intermediates}); err != nil {
		return fmt.Errorf("API serving certificate is not trusted for %s: %w", hostname, err)
	}
	return nil
}
