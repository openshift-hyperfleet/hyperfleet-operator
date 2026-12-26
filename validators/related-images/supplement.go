// Copyright 2026.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"sigs.k8s.io/yaml"
)

func supplementFile(csvPath, sourcePath string) error {
	generated, err := os.ReadFile(csvPath)
	if err != nil {
		return fmt.Errorf("read generated CSV: %w", err)
	}
	source, err := os.ReadFile(sourcePath)
	if err != nil {
		return fmt.Errorf("read source CSV: %w", err)
	}
	merged, err := supplementImages(generated, source)
	if err != nil {
		return err
	}
	return os.WriteFile(csvPath, merged, 0o600)
}

// operator-sdk derives relatedImages from the install Deployment, replacing
// the base list. Restore bootstrap-only entries without exposing them as
// unnecessary environment variables on the runtime manager.
func supplementImages(generated, source []byte) ([]byte, error) {
	var base, csv csvDocument
	if err := yaml.Unmarshal(source, &base); err != nil {
		return nil, fmt.Errorf("parse source CSV: %w", err)
	}
	if err := yaml.Unmarshal(generated, &csv); err != nil {
		return nil, fmt.Errorf("parse generated CSV: %w", err)
	}
	if len(base.Spec.RelatedImages) == 0 || len(csv.Spec.RelatedImages) == 0 {
		return nil, errors.New("source and generated CSVs must each list relatedImages")
	}
	merged := csv.Spec.RelatedImages
	byName := make(map[string]string, len(merged))
	byImage := make(map[string]string, len(merged))
	for _, entry := range merged {
		byName[entry.Name], byImage[entry.Image] = entry.Image, entry.Name
	}
	for _, entry := range base.Spec.RelatedImages {
		if entry.Name == "" || !isSHA256DigestPullspec(entry.Image) {
			return nil, fmt.Errorf("source related image %q must have a name and a sha256 digest", entry.Name)
		}
		if previous, ok := byName[entry.Name]; ok && previous != entry.Image {
			return nil, fmt.Errorf("related image %q has conflicting pullspecs", entry.Name)
		}
		if previous, ok := byImage[entry.Image]; ok {
			if previous != entry.Name {
				return nil, fmt.Errorf("related image %q already listed as %q", entry.Name, previous)
			}
			continue
		}
		merged = append(merged, entry)
		byName[entry.Name], byImage[entry.Image] = entry.Image, entry.Name
	}

	// Retain all other generated fields, including those the validator does not read.
	var doc map[string]json.RawMessage
	if err := yaml.Unmarshal(generated, &doc); err != nil {
		return nil, fmt.Errorf("decode generated CSV: %w", err)
	}
	var spec map[string]json.RawMessage
	if err := json.Unmarshal(doc["spec"], &spec); err != nil {
		return nil, fmt.Errorf("decode generated CSV spec: %w", err)
	}
	encoded, err := json.Marshal(merged)
	if err != nil {
		return nil, err
	}
	spec["relatedImages"] = encoded
	doc["spec"], err = json.Marshal(spec)
	if err != nil {
		return nil, err
	}
	return yaml.Marshal(doc)
}
