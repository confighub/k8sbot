// Copyright (C) ConfigHub, Inc.
// SPDX-License-Identifier: MIT

package main

import (
	"fmt"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/yaml"
)

// conditionNoise names the fields dropped from every condition: they change
// when a controller re-checks, not when what it found changes, so copying them
// would write a Revision for every heartbeat.
var conditionNoise = map[string]bool{
	"lastTransitionTime": true,
	"lastHeartbeatTime":  true,
	"lastUpdateTime":     true,
	"lastProbeTime":      true,
	"observedGeneration": true,
}

// observeRule is one entry of an observe Unit: the paths to copy from every
// resource of one type.
type observeRule struct {
	APIVersion string   `json:"apiVersion"`
	Kind       string   `json:"kind"`
	Paths      []string `json:"paths"`
	// Where narrows the rule to the Units a ConfigHub filter on Units matches,
	// such as "Annotations ? 'confighub.com/observe'" or "Labels.Tier = 'edge'".
	// Empty, the rule covers every Unit released to the Target.
	Where string `json:"where,omitempty"`
}

// observeSpec is the observe file, which in ConfigHub is an AppConfig/YAML
// Unit rendered into the ConfigMap k8sbot mounts:
//
//	space: my-cluster-observed
//	observe:
//	  - apiVersion: platform.example.com/v1alpha1
//	    kind: XCluster
//	    paths:
//	      - status.atProvider
//	      - status.conditions
//	    where: Labels.Tier = 'edge'    # optional
type observeSpec struct {
	// Space is the slug of the Space observed Units are written to.
	Space   string        `json:"space"`
	Observe []observeRule `json:"observe"`
	// ConfigHub is the header ConfigHub reads to render the Unit as a file. It
	// is not in the rendered file, and is accepted for a file written from the
	// Unit's own data.
	ConfigHub map[string]any `json:"configHub,omitempty"`
}

// parseObserveSpec reads the observe file. A rule that could not be followed is
// refused with the reason, so that its author hears of it in k8sbot's log
// rather than seeing nothing copied.
func parseObserveSpec(data []byte) (observeSpec, error) {
	var spec observeSpec
	if err := yaml.UnmarshalStrict(data, &spec); err != nil {
		return observeSpec{}, err
	}
	spec.Space = strings.TrimSpace(spec.Space)
	seen := map[string]bool{}
	for i, rule := range spec.Observe {
		// One rule per type: which paths a resource gets must not depend on
		// which of two rules listed its Unit first.
		if seen[rule.APIVersion+"/"+rule.Kind] {
			return observeSpec{}, fmt.Errorf("observe[%d]: a second rule for %s %s", i, rule.APIVersion, rule.Kind)
		}
		seen[rule.APIVersion+"/"+rule.Kind] = true
		if rule.APIVersion == "" || rule.Kind == "" {
			return observeSpec{}, fmt.Errorf("observe[%d]: apiVersion and kind are required", i)
		}
		if len(rule.Paths) == 0 {
			return observeSpec{}, fmt.Errorf("observe[%d] (%s %s): paths is empty; name the fields to copy", i, rule.APIVersion, rule.Kind)
		}
		// A Secret's content is never copied into a Unit, whatever is asked.
		if rule.APIVersion == "v1" && rule.Kind == "Secret" {
			return observeSpec{}, fmt.Errorf("observe[%d]: Secrets are not observed", i)
		}
		for _, path := range rule.Paths {
			if len(splitPath(path)) == 0 {
				return observeSpec{}, fmt.Errorf("observe[%d] (%s %s): empty path", i, rule.APIVersion, rule.Kind)
			}
		}
	}
	return spec, nil
}

// splitPath splits a dotted path into its keys. A leading dot is allowed, as
// in .status.atProvider. Keys are map keys only: a path does not index a list.
func splitPath(path string) []string {
	var keys []string
	for key := range strings.SplitSeq(strings.TrimSpace(path), ".") {
		if key != "" {
			keys = append(keys, key)
		}
	}
	return keys
}

// projectObserved returns what k8sbot records of a live object: its identity
// (apiVersion, kind, metadata.name, metadata.namespace) and the value at each
// of paths, at the same place in the document. A path the object does not have
// is left out. Lists of conditions are rewritten by normalizeObserved.
//
// The result holds nothing that changes between two reads of an object whose
// selected fields did not change, so its encoding doubles as the signature that
// decides whether there is anything to write.
func projectObserved(object map[string]any, paths []string) map[string]any {
	out := map[string]any{}
	for _, key := range []string{"apiVersion", "kind"} {
		if value, ok := object[key]; ok {
			out[key] = value
		}
	}
	if metadata, ok := object["metadata"].(map[string]any); ok {
		identity := map[string]any{}
		for _, key := range []string{"name", "namespace"} {
			if value, ok := metadata[key]; ok {
				identity[key] = value
			}
		}
		out["metadata"] = identity
	}

	// Shorter paths first, so that status and then status.conditions leaves the
	// narrower one inside the wider rather than replaced by it.
	sorted := append([]string(nil), paths...)
	sort.SliceStable(sorted, func(i, j int) bool { return len(splitPath(sorted[i])) < len(splitPath(sorted[j])) })
	for _, path := range sorted {
		keys := splitPath(path)
		value, ok := lookupPath(object, keys)
		if !ok {
			continue
		}
		setPath(out, keys, normalizeObserved(runtime.DeepCopyJSONValue(value)))
	}
	return out
}

// lookupPath reads the value at keys, descending through maps only.
func lookupPath(object map[string]any, keys []string) (any, bool) {
	var current any = object
	for _, key := range keys {
		m, ok := current.(map[string]any)
		if !ok {
			return nil, false
		}
		if current, ok = m[key]; !ok {
			return nil, false
		}
	}
	return current, true
}

// setPath writes value at keys, making the maps on the way. A value in the way
// that is not a map is replaced.
func setPath(object map[string]any, keys []string, value any) {
	for _, key := range keys[:len(keys)-1] {
		next, ok := object[key].(map[string]any)
		if !ok {
			next = map[string]any{}
			object[key] = next
		}
		object = next
	}
	object[keys[len(keys)-1]] = value
}

// normalizeObserved rewrites every list of conditions under value as a map
// keyed by condition type, without the fields in conditionNoise:
//
//	conditions:
//	  Ready:
//	    status: "True"
//	    reason: Available
//
// A list is one of conditions when it is not empty and each element is a map
// with a string type no other element has. Keyed by type, a condition has a
// path that does not depend on the order a controller wrote the list in, which
// is what a Link or a filter needs, and reordering alone changes nothing.
func normalizeObserved(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		for key, child := range typed {
			typed[key] = normalizeObserved(child)
		}
		return typed
	case []any:
		if conditions, ok := conditionsByType(typed); ok {
			return conditions
		}
		for i, child := range typed {
			typed[i] = normalizeObserved(child)
		}
		return typed
	}
	return value
}

func conditionsByType(list []any) (map[string]any, bool) {
	if len(list) == 0 {
		return nil, false
	}
	byType := make(map[string]any, len(list))
	for _, element := range list {
		condition, ok := element.(map[string]any)
		if !ok {
			return nil, false
		}
		conditionType, ok := condition["type"].(string)
		if !ok || conditionType == "" {
			return nil, false
		}
		if _, duplicate := byType[conditionType]; duplicate {
			return nil, false
		}
		kept := make(map[string]any, len(condition))
		for key, value := range condition {
			if key == "type" || conditionNoise[key] {
				continue
			}
			kept[key] = normalizeObserved(value)
		}
		byType[conditionType] = kept
	}
	return byType, true
}

// encodeObserved renders a projection as YAML. Keys are sorted, so the same
// projection always renders the same bytes.
func encodeObserved(projection map[string]any) ([]byte, error) {
	return yaml.Marshal(projection)
}
