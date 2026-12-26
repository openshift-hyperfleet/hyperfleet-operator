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

package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/dynamic"
	sigsyaml "sigs.k8s.io/yaml"
)

const (
	prerequisiteRevisionAnnotation = "hyperfleet.io/gateway-prerequisite-revision"
	managerDeployment              = "hyperfleet-operator-controller-manager"
)

// Use the identities of the installed definitions rather than wall-clock time
// or the result of this invocation's creates. A retry after interrupted setup
// still rolls a base manager, but repeats against the same definitions do not.
func prerequisiteRevision(ctx context.Context, client dynamic.Interface, sets []provider) (string, error) {
	var entries []string
	for _, set := range sets {
		for _, obj := range set.objects {
			if obj.GetKind() != crdKind {
				continue
			}
			live, err := obj.api(client).Get(ctx, obj.GetName(), metav1.GetOptions{})
			if err != nil {
				return "", fmt.Errorf("read gateway prerequisite revision for %s: %w", obj, err)
			}
			if live.GetUID() == "" || live.GetDeletionTimestamp() != nil {
				return "", fmt.Errorf("cannot record revision for %s: definition has no UID or is terminating", obj)
			}
			entries = append(entries, obj.GetName()+"="+string(live.GetUID()))
		}
	}
	if len(entries) == 0 {
		return "", errors.New("no gateway prerequisite definitions")
	}
	slices.Sort(entries)
	return fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(entries, "\n")))), nil
}

// Include the marker in the same apply as the normal Deployment and RBAC so
// a fresh install starts once and an existing manager rolls onto the new template.
func markManagerManifest(raw []byte, revision string) ([]byte, error) {
	reader := yaml.NewYAMLReader(bufio.NewReader(bytes.NewReader(raw)))
	var out bytes.Buffer
	marked := false
	for {
		doc, err := reader.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read operator manifest: %w", err)
		}
		var manifest unstructured.Unstructured
		if err := sigsyaml.Unmarshal(doc, &manifest.Object); err != nil {
			return nil, fmt.Errorf("decode operator manifest: %w", err)
		}
		if len(manifest.Object) == 0 {
			continue
		}
		if manifest.GetAPIVersion() == "apps/v1" && manifest.GetKind() == deployKind &&
			manifest.GetName() == managerDeployment {
			if marked {
				return nil, fmt.Errorf("duplicate manager Deployment %q in operator manifest", managerDeployment)
			}
			if err := unstructured.SetNestedField(manifest.Object, revision,
				"spec", "template", "metadata", "annotations", prerequisiteRevisionAnnotation); err != nil {
				return nil, fmt.Errorf("mark manager pod template: %w", err)
			}
			doc, err = sigsyaml.Marshal(manifest.Object)
			if err != nil {
				return nil, fmt.Errorf("encode marked manager Deployment: %w", err)
			}
			marked = true
		}
		if out.Len() != 0 {
			out.WriteString("---\n")
		}
		out.Write(doc)
		if !bytes.HasSuffix(doc, []byte("\n")) {
			out.WriteByte('\n')
		}
	}
	if !marked {
		return nil, fmt.Errorf("manager Deployment %q not found in operator manifest", managerDeployment)
	}
	return out.Bytes(), nil
}
