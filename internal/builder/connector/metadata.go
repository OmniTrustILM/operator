/*
Copyright The ILM Authors.

SPDX-License-Identifier: Apache-2.0
*/

package connector

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	otilmv1alpha1 "github.com/OmniTrustILM/operator/api/v1alpha1"
)

// Environment variables of the operator that name the metadata common to all connectors. Each
// holds a JSON object of strings; empty or unset names none.
const (
	EnvCommonLabels      = "CONNECTOR_COMMON_LABELS"
	EnvCommonAnnotations = "CONNECTOR_COMMON_ANNOTATIONS"
)

// revisionAnnotation belongs to the Deployment controller, which writes its own value back.
const revisionAnnotation = "deployment.kubernetes.io/revision"

// CommonMetadata is the labels and annotations the operator adds to every object of every
// connector.
type CommonMetadata struct {
	Labels      map[string]string
	Annotations map[string]string
}

// CommonMetadataFromEnv reads and validates the operator's common metadata. The error names the
// variable at fault.
func CommonMetadataFromEnv(getenv func(string) string) (CommonMetadata, error) {
	labels, err := parseStringMap(getenv(EnvCommonLabels), validateLabel)
	if err != nil {
		return CommonMetadata{}, fmt.Errorf("%s: %w", EnvCommonLabels, err)
	}
	annotations, err := parseStringMap(getenv(EnvCommonAnnotations), validateAnnotation)
	if err != nil {
		return CommonMetadata{}, fmt.Errorf("%s: %w", EnvCommonAnnotations, err)
	}
	return CommonMetadata{Labels: labels, Annotations: annotations}, nil
}

func parseStringMap(raw string, validate func(key, value string) []string) (map[string]string, error) {
	if raw == "" {
		return nil, nil
	}
	var parsed map[string]*string
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return nil, fmt.Errorf("not a JSON object of strings: %w", err)
	}
	if parsed == nil {
		return nil, errors.New("not a JSON object of strings: null")
	}
	values := make(map[string]string, len(parsed))
	for key, value := range parsed {
		if value == nil {
			return nil, fmt.Errorf("key %q: the value is null", key)
		}
		if problems := validate(key, *value); len(problems) > 0 {
			return nil, errors.New(fmt.Sprintf("key %q: ", key) + strings.Join(problems, "; "))
		}
		values[key] = *value
	}
	return values, nil
}

func validateLabel(key, value string) []string {
	return append(validation.IsQualifiedName(key), validation.IsValidLabelValue(value)...)
}

// validateAnnotation checks the key alone, lower-cased as the apiserver does.
func validateAnnotation(key, _ string) []string {
	return validation.IsQualifiedName(strings.ToLower(key))
}

// ApplyCommonMetadata adds the connector's commonLabels and commonAnnotations, then the
// operator's, to obj, and to the pod template of a Deployment. A key obj already carries keeps
// its value, and selectors are not touched.
func ApplyCommonMetadata(obj client.Object, conn *otilmv1alpha1.Connector, global CommonMetadata) {
	own := make(map[string]string, len(conn.Spec.CommonLabels))
	for key, value := range conn.Spec.CommonLabels {
		own[key] = string(value)
	}
	labels := []map[string]string{own, global.Labels}
	annotations := []map[string]string{conn.Spec.CommonAnnotations, global.Annotations}

	obj.SetLabels(fillMissing(obj.GetLabels(), labels...))
	obj.SetAnnotations(fillMissing(obj.GetAnnotations(), annotations...))
	if deploy, ok := obj.(*appsv1.Deployment); ok {
		delete(deploy.Annotations, revisionAnnotation)
		template := &deploy.Spec.Template
		template.Labels = fillMissing(template.Labels, labels...)
		template.Annotations = fillMissing(template.Annotations, annotations...)
	}
}

// fillMissing returns a copy of base with the keys of sources that it lacks, an earlier source
// winning over a later one. base and sources are not written to: a builder may hand over a map of
// the CR's spec as it is.
func fillMissing(base map[string]string, sources ...map[string]string) map[string]string {
	filled := maps.Clone(base)
	for _, source := range sources {
		for key, value := range source {
			if _, ok := filled[key]; ok {
				continue
			}
			if filled == nil {
				filled = map[string]string{}
			}
			filled[key] = value
		}
	}
	return filled
}
