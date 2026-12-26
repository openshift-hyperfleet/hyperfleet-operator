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

package apply

import (
	"context"
	"errors"
	"fmt"
	"reflect"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	hyperfleetv1alpha1 "github.com/openshift-hyperfleet/hyperfleet-operator/api/v1alpha1"
)

const configKind = "HyperFleetConfig"

var ErrForeignOwner = errors.New("not controlled by this HyperFleetConfig")

// OwnedObject creates or applies a namespaced operand without taking over a
// same-name object. The reader must bypass the manager cache. The caller
// retries conflicts, including an AlreadyExists from a concurrent create.
// On success, desired contains the server's current object, including status.
func OwnedObject(
	ctx context.Context, c client.Client, reader client.Reader, owner *hyperfleetv1alpha1.HyperFleetConfig,
	scheme *runtime.Scheme, desired client.Object,
) error {
	if err := validateOwnedRequest(reader, owner, desired); err != nil {
		return err
	}
	kind := desired.GetObjectKind().GroupVersionKind().Kind
	key := client.ObjectKeyFromObject(desired)
	if err := ctrl.SetControllerReference(owner, desired, scheme); err != nil {
		return fmt.Errorf("set controller reference on %s %s: %w", kind, key, err)
	}
	live := emptyOperand(desired)
	if err := reader.Get(ctx, key, live); apierrors.IsNotFound(err) {
		// Apply on an absent name could overwrite a concurrently created operand.
		if err := c.Create(ctx, desired, client.FieldOwner(FieldManager)); err != nil {
			return fmt.Errorf("create %s %s: %w", kind, key, err)
		}
		return nil
	} else if err != nil {
		return fmt.Errorf("read %s %s: %w", kind, key, err)
	}
	if err := RequireControllerOwner(owner, live); err != nil {
		return err
	}
	if live.GetDeletionTimestamp() != nil {
		return fmt.Errorf("%s %s is terminating", kind, key)
	}
	if live.GetResourceVersion() == "" || live.GetUID() == "" {
		return fmt.Errorf("live %s %s has no UID or resource version", kind, key)
	}
	// ForceOwnership moves field ownership, not object ownership. These server
	// preconditions prevent a replacement or owner edit racing the live check.
	patch := desired.DeepCopyObject().(client.Object)
	patch.SetResourceVersion(live.GetResourceVersion())
	patch.SetUID(live.GetUID())
	if err := Object(ctx, c, patch); err != nil {
		return fmt.Errorf("apply owned %s %s: %w", kind, key, err)
	}
	current := emptyOperand(desired)
	if err := reader.Get(ctx, key, current); err != nil {
		return fmt.Errorf("refresh %s %s after apply: %w", kind, key, err)
	}
	if live.GetUID() != current.GetUID() || current.GetDeletionTimestamp() != nil {
		return fmt.Errorf("%s %s was replaced or is terminating after apply", kind, key)
	}
	if err := RequireControllerOwner(owner, current); err != nil {
		return err
	}
	reflect.ValueOf(desired).Elem().Set(reflect.ValueOf(current).Elem())
	return nil
}

// DeleteOwnedObject prunes only an operand controlled by owner, with UID and
// resource version preconditions. It returns true while an owned deletion is
// in progress, including after the initial DELETE request is accepted.
func DeleteOwnedObject(
	ctx context.Context, c client.Client, reader client.Reader, owner *hyperfleetv1alpha1.HyperFleetConfig,
	identity client.Object,
) (bool, error) {
	if err := validateOwnedRequest(reader, owner, identity); err != nil {
		return false, err
	}
	kind := identity.GetObjectKind().GroupVersionKind().Kind
	key := client.ObjectKeyFromObject(identity)
	live := emptyOperand(identity)
	// An unserved API cannot hold an owned operand: a kind whose CRD is gone
	// or was never installed is nothing to prune, not a cleanup failure.
	// Forbidden or failed discovery produces other errors and stays fatal.
	if err := reader.Get(ctx, key, live); apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
		return false, nil
	} else if err != nil {
		return false, fmt.Errorf("read %s %s before prune: %w", kind, key, err)
	}
	if err := RequireControllerOwner(owner, live); err != nil {
		return false, err
	}
	if live.GetDeletionTimestamp() != nil {
		return true, nil
	}
	uid, rv := live.GetUID(), live.GetResourceVersion()
	if uid == "" || rv == "" {
		return false, fmt.Errorf("live %s %s has no UID or resource version", kind, key)
	}
	err := c.Delete(ctx, live, client.Preconditions{UID: &uid, ResourceVersion: &rv})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("prune %s %s: %w", kind, key, err)
	}
	return true, nil
}

// API decoding can retain fields omitted by the server when the target isn't
// empty. Ownership and status checks must use only actually observed data.
func emptyOperand(obj client.Object) client.Object {
	empty := reflect.New(reflect.TypeOf(obj).Elem()).Interface().(client.Object)
	empty.GetObjectKind().SetGroupVersionKind(obj.GetObjectKind().GroupVersionKind())
	return empty
}

func validateOwnedRequest(reader client.Reader, owner *hyperfleetv1alpha1.HyperFleetConfig, obj client.Object) error {
	if reader == nil || owner.UID == "" || obj.GetNamespace() == "" {
		return fmt.Errorf("guarded operand writes require a live reader, an owner UID, and a namespaced operand")
	}
	return nil
}

// RequireControllerOwner checks the controller reference on a live object.
func RequireControllerOwner(owner *hyperfleetv1alpha1.HyperFleetConfig, live client.Object) error {
	ref := metav1.GetControllerOfNoCopy(live)
	if ref == nil || ref.UID != owner.UID || ref.Name != owner.Name ||
		ref.APIVersion != hyperfleetv1alpha1.GroupVersion.String() || ref.Kind != configKind {
		return fmt.Errorf("%s %s is %w; leaving it unchanged",
			live.GetObjectKind().GroupVersionKind().Kind, client.ObjectKeyFromObject(live), ErrForeignOwner)
	}
	return nil
}
