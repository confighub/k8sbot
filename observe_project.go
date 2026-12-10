// Copyright (C) ConfigHub, Inc.
// SPDX-License-Identifier: MIT

package main

import (
	"fmt"
	"k8s.io/apimachinery/pkg/api/resource"
	"math"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/confighub/sdk/core/configkit/yamlkit"
	"github.com/confighub/sdk/core/function/api"
	"github.com/confighub/sdk/core/third_party/gaby"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/yaml"
)

// conditionNoise names the fields left out of every condition: they change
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
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	// Paths are the fields to copy, in ConfigHub's path syntax, the one
	// functions and Links use: dotted keys, ?key=value to pick a list element by
	// one of its fields (status.loadBalancer.ingress.?ipMode=VIP.ip), * for
	// every element or key.
	Paths []string `json:"paths"`
	// Where narrows the rule to the Units a ConfigHub filter on Units matches,
	// such as "Annotations ? 'confighub.com/observe'" or "Labels.Tier = 'edge'".
	// Empty, the rule covers every Unit released to the Target.
	Where string `json:"where,omitempty"`
	// WhereData narrows the rule to the Units holding a resource of the rule's
	// type that a ConfigHub data filter matches, such as
	// "spec.type = 'LoadBalancer'".
	WhereData string `json:"whereData,omitempty"`
	// Tolerance, a percentage, is how far a quantity -- a string such as 442m,
	// 250Mi or 977035968 -- may move from what was last written before it is
	// written again. Status that is recomputed continuously, as a
	// VerticalPodAutoscaler's recommendation bounds are, would otherwise make
	// a Revision at every small change. Anything else that changes is written
	// as soon as it changes. Unset, it is 5; 0 writes every change.
	Tolerance *float64 `json:"tolerance,omitempty"`
	// MaxAge is the longest a change within the tolerance waits to be written,
	// as a Go duration such as 30m. Unset, it is an hour.
	MaxAge string `json:"maxAge,omitempty"`
	// MinInterval is the least time between two writes of one resource's
	// observed Unit, as a Go duration such as 1h: what changes meanwhile is
	// written, as it then is, when the interval is up. For status read now and
	// then rather than watched, such as a VerticalPodAutoscaler's
	// recommendation. Unset, it is 30s.
	MinInterval string `json:"minInterval,omitempty"`

	// tolerance and maxAge are Tolerance, as a fraction, and MaxAge, with their
	// defaults applied. minInterval is MinInterval, 0 when unset.
	tolerance   float64
	maxAge      time.Duration
	minInterval time.Duration
}

const (
	// observeDefaultTolerance and observeDefaultMaxAge are a rule's Tolerance
	// and MaxAge when it sets none.
	observeDefaultTolerance = 5.0
	observeDefaultMaxAge    = time.Hour
)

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
//	    where: Labels.Tier = 'edge'           # optional
//	    whereData: spec.region = 'us-east-1'  # optional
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
		// The rule is refused here, where its author hears of it; startWatch
		// and report refuse again, by what the cluster says the type is.
		if isSecretType(rule.APIVersion, rule.Kind) {
			return observeSpec{}, fmt.Errorf("observe[%d]: Secrets are never observed", i)
		}
		for _, path := range rule.Paths {
			if cleanPath(path) == "" {
				return observeSpec{}, fmt.Errorf("observe[%d] (%s %s): empty path", i, rule.APIVersion, rule.Kind)
			}
		}
		tolerance := observeDefaultTolerance
		if rule.Tolerance != nil {
			tolerance = *rule.Tolerance
		}
		if tolerance < 0 || tolerance >= 100 {
			return observeSpec{}, fmt.Errorf("observe[%d] (%s %s): tolerance %v is not a percentage from 0 up to 100", i, rule.APIVersion, rule.Kind, tolerance)
		}
		spec.Observe[i].tolerance = tolerance / 100
		spec.Observe[i].maxAge = observeDefaultMaxAge
		if rule.MaxAge != "" {
			maxAge, err := time.ParseDuration(rule.MaxAge)
			if err != nil || maxAge <= 0 {
				return observeSpec{}, fmt.Errorf("observe[%d] (%s %s): maxAge %q is not a positive duration such as 30m", i, rule.APIVersion, rule.Kind, rule.MaxAge)
			}
			spec.Observe[i].maxAge = maxAge
		}
		if rule.MinInterval != "" {
			minInterval, err := time.ParseDuration(rule.MinInterval)
			if err != nil || minInterval <= 0 {
				return observeSpec{}, fmt.Errorf("observe[%d] (%s %s): minInterval %q is not a positive duration such as 1h", i, rule.APIVersion, rule.Kind, rule.MinInterval)
			}
			spec.Observe[i].minInterval = minInterval
		}
	}
	return spec, nil
}

// withinTolerance reports whether observed differs from written, both decoded
// from what is written, only in quantities each within tolerance, a fraction,
// of its written value. A quantity is a string Kubernetes parses as one; every
// other value, and the shape of maps and lists, must be the same.
func withinTolerance(written, observed any, tolerance float64) bool {
	switch w := written.(type) {
	case map[string]any:
		o, ok := observed.(map[string]any)
		if !ok || len(o) != len(w) {
			return false
		}
		for key, value := range w {
			other, ok := o[key]
			if !ok || !withinTolerance(value, other, tolerance) {
				return false
			}
		}
		return true
	case []any:
		o, ok := observed.([]any)
		if !ok || len(o) != len(w) {
			return false
		}
		for i := range w {
			if !withinTolerance(w[i], o[i], tolerance) {
				return false
			}
		}
		return true
	case string:
		o, ok := observed.(string)
		if !ok {
			return false
		}
		if o == w {
			return true
		}
		wq, err := resource.ParseQuantity(w)
		if err != nil {
			return false
		}
		oq, err := resource.ParseQuantity(o)
		if err != nil {
			return false
		}
		from, to := wq.AsApproximateFloat64(), oq.AsApproximateFloat64()
		return math.Abs(to-from) <= tolerance*math.Abs(from)
	default:
		return reflect.DeepEqual(written, observed)
	}
}

// isSecretType reports whether a type is the Kubernetes Secret, however the
// rule spells it: the core group at any version, the kind in any case.
func isSecretType(apiVersion, kind string) bool {
	return !strings.Contains(apiVersion, "/") && strings.EqualFold(strings.TrimSpace(kind), "Secret")
}

// cleanPath trims a path and the leading dot it may be written with, as in
// .status.atProvider.
func cleanPath(path string) string {
	return strings.TrimLeft(strings.TrimSpace(path), ".")
}

// withObservedSchema adds the configHub section an AppConfig/YAML Unit names
// its contents by. ConfigHub reads the Unit's resource type from
// configHub.configSchema and its name from configHub.configName. The type is
// the observed resource's own with /status after it, as
// autoscaling.k8s.io/v1/VerticalPodAutoscaler/status, so that what selects
// Units by the resource's type -- a Trigger, a where on ResourceType --
// does not take the observed Unit for the one that declares the resource. The
// name is <namespace>/<name>, as ConfigHub names a Kubernetes resource:
// /<name> for a cluster-scoped one.
func withObservedSchema(observed map[string]any) map[string]any {
	apiVersion, _ := observed["apiVersion"].(string)
	kind, _ := observed["kind"].(string)
	metadata, _ := observed["metadata"].(map[string]any)
	name, _ := metadata["name"].(string)
	namespace, _ := metadata["namespace"].(string)
	if apiVersion == "" || kind == "" || name == "" {
		return observed
	}
	observed["configHub"] = map[string]any{
		"configSchema": apiVersion + "/" + kind + "/status",
		"configName":   namespace + "/" + name,
	}
	return observed
}

// projectObserved returns what k8sbot records of a live object: its identity
// (apiVersion, kind, metadata.name, metadata.namespace) and the value at each
// of paths, at the same place in the document. A path the object does not
// have is left out. Of a list a path reaches into, only the elements it
// selects are kept, still as a list, and an element picked by ?key=value
// keeps that key, so the path that selected a value finds it in the result
// too, which is what a Link from the observed Unit needs. Lists of conditions are tidied by
// normalizeObserved.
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

	// ConfigHub's own resolver turns each path into the concrete paths it
	// selects in this object.
	var resolved [][]string
	if encoded, err := yaml.Marshal(object); err == nil {
		if doc, err := gaby.ParseYAML(encoded); err == nil {
			for _, path := range paths {
				found, err := yamlkit.ResolveAssociativePaths(doc, api.UnresolvedPath(cleanPath(path)), "", false, nil)
				if err != nil {
					continue
				}
				asked := gaby.DotPathToSlice(cleanPath(path))
				for _, info := range found {
					segments := gaby.DotPathToSlice(string(info.Path))
					resolved = append(resolved, segments)
					// An element picked by ?key=value keeps that key, or the
					// same path would not find the element in the result.
					for i, segment := range asked {
						if len(asked) != len(segments) || !strings.HasPrefix(segment, "?") {
							continue
						}
						key, _, _ := strings.Cut(strings.TrimPrefix(segment, "?"), "=")
						key, _, _ = strings.Cut(key, ":")
						resolved = append(resolved, append(append([]string(nil), segments[:i+1]...), key))
					}
				}
			}
		}
	}
	// Shorter paths first, so that status and then status.conditions leaves the
	// narrower one inside the wider rather than replaced by it.
	sort.SliceStable(resolved, func(i, j int) bool { return len(resolved[i]) < len(resolved[j]) })
	var selected any = out
	for _, segments := range resolved {
		if placed, ok := placeAt(selected, object, segments); ok {
			selected = placed
		}
	}
	out, _ = normalizeObserved(denseLists(selected)).(map[string]any)
	return out
}

// sparseList is a list of which only some elements were selected, by index.
type sparseList map[int]any

// placeAt copies the value at segments in src into dst, at the same place,
// and returns dst, made if it was nil. A segment is a map key, or an index
// where src is a list. It reports whether src has the value.
func placeAt(dst, src any, segments []string) (any, bool) {
	if len(segments) == 0 {
		return runtime.DeepCopyJSONValue(src), true
	}
	switch source := src.(type) {
	case map[string]any:
		value, ok := source[segments[0]]
		if !ok {
			return dst, false
		}
		into, _ := dst.(map[string]any)
		if into == nil {
			into = map[string]any{}
		}
		child, ok := placeAt(into[segments[0]], value, segments[1:])
		if !ok {
			return dst, false
		}
		into[segments[0]] = child
		return into, true
	case []any:
		index, err := strconv.Atoi(segments[0])
		if err != nil || index < 0 || index >= len(source) {
			return dst, false
		}
		// A wider path copied the whole list already: the element is in it.
		if whole, ok := dst.([]any); ok && index < len(whole) {
			child, ok := placeAt(whole[index], source[index], segments[1:])
			if ok {
				whole[index] = child
			}
			return whole, ok
		}
		into, _ := dst.(sparseList)
		if into == nil {
			into = sparseList{}
		}
		child, ok := placeAt(into[index], source[index], segments[1:])
		if !ok {
			return dst, false
		}
		into[index] = child
		return into, true
	}
	return dst, false
}

// denseLists turns every sparseList under value into a list of its elements,
// in the order they have in the object.
func denseLists(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		for key, child := range typed {
			typed[key] = denseLists(child)
		}
		return typed
	case []any:
		for i, child := range typed {
			typed[i] = denseLists(child)
		}
		return typed
	case sparseList:
		indexes := make([]int, 0, len(typed))
		for index := range typed {
			indexes = append(indexes, index)
		}
		sort.Ints(indexes)
		list := make([]any, 0, len(typed))
		for _, index := range indexes {
			list = append(list, denseLists(typed[index]))
		}
		return list
	}
	return value
}

// normalizeObserved tidies every list of conditions under value: the fields in
// conditionNoise are left out, and the list is ordered by condition type. It
// stays a list, in the resource's own shape, where a path picks a condition by
// its type: status.conditions.?type=Ready.status.
//
// A list is one of conditions when it is not empty and each element is a map
// with a string type no other element has. Ordered by type, a controller that
// writes the same conditions in another order changes nothing.
func normalizeObserved(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		for key, child := range typed {
			typed[key] = normalizeObserved(child)
		}
		return typed
	case []any:
		for i, child := range typed {
			typed[i] = normalizeObserved(child)
		}
		if isConditions(typed) {
			for _, element := range typed {
				condition := element.(map[string]any)
				for key := range conditionNoise {
					delete(condition, key)
				}
			}
			sort.SliceStable(typed, func(i, j int) bool {
				return typed[i].(map[string]any)["type"].(string) < typed[j].(map[string]any)["type"].(string)
			})
		}
		return typed
	}
	return value
}

func isConditions(list []any) bool {
	if len(list) == 0 {
		return false
	}
	seen := make(map[string]bool, len(list))
	for _, element := range list {
		condition, ok := element.(map[string]any)
		if !ok {
			return false
		}
		conditionType, ok := condition["type"].(string)
		if !ok || conditionType == "" || seen[conditionType] {
			return false
		}
		seen[conditionType] = true
	}
	return true
}

// encodeObserved renders a projection as YAML. Keys are sorted, so the same
// projection always renders the same bytes, except that the configHub section
// comes first, where a reader looks for what the Unit holds. It is rendered on
// its own and the rest after it: two mappings one after the other are one.
func encodeObserved(projection map[string]any) ([]byte, error) {
	section, ok := projection["configHub"]
	if !ok {
		return yaml.Marshal(projection)
	}
	head, err := yaml.Marshal(map[string]any{"configHub": section})
	if err != nil {
		return nil, err
	}
	rest := make(map[string]any, len(projection)-1)
	for key, value := range projection {
		if key != "configHub" {
			rest[key] = value
		}
	}
	body, err := yaml.Marshal(rest)
	if err != nil {
		return nil, err
	}
	return append(head, body...), nil
}
