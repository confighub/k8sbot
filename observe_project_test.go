// Copyright (C) ConfigHub, Inc.
// SPDX-License-Identifier: MIT

package main

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/yaml"
)

const liveCluster = `
apiVersion: platform.example.com/v1alpha1
kind: XCluster
metadata:
  name: team-a
  namespace: clusters
  resourceVersion: "812"
  annotations:
    note: not copied
spec:
  region: us-east-1
status:
  observedGeneration: 4
  atProvider:
    arn: arn:aws:eks:us-east-1:111122223333:cluster/team-a
    endpoint: https://team-a.example.com
  conditions:
    - type: Synced
      status: "True"
      reason: ReconcileSuccess
      lastTransitionTime: "2026-12-01T10:00:00Z"
    - type: Ready
      status: "False"
      reason: Creating
      lastTransitionTime: "2026-12-01T10:00:05Z"
      observedGeneration: 4
`

func decodeObject(t *testing.T, text string) map[string]any {
	t.Helper()
	var object map[string]any
	if err := yaml.Unmarshal([]byte(text), &object); err != nil {
		t.Fatal(err)
	}
	return object
}

func TestProjectObserved(t *testing.T) {
	got, err := encodeObserved(projectObserved(decodeObject(t, liveCluster), []string{".status.conditions", "status.atProvider", "status.missing"}))
	if err != nil {
		t.Fatal(err)
	}
	want := `apiVersion: platform.example.com/v1alpha1
kind: XCluster
metadata:
  name: team-a
  namespace: clusters
status:
  atProvider:
    arn: arn:aws:eks:us-east-1:111122223333:cluster/team-a
    endpoint: https://team-a.example.com
  conditions:
  - reason: Creating
    status: "False"
    type: Ready
  - reason: ReconcileSuccess
    status: "True"
    type: Synced
`
	if string(got) != want {
		t.Errorf("projection:\n%s\nwant:\n%s", got, want)
	}
}

// What is written must not change when only the noise does: a condition's
// timestamps, the order of the list, a field no path selects.
func TestProjectObservedIgnoresNoise(t *testing.T) {
	paths := []string{"status.atProvider", "status.conditions"}
	before, _ := encodeObserved(projectObserved(decodeObject(t, liveCluster), paths))

	changed := decodeObject(t, liveCluster)
	status := changed["status"].(map[string]any)
	status["observedGeneration"] = int64(5)
	conditions := status["conditions"].([]any)
	conditions[0], conditions[1] = conditions[1], conditions[0]
	conditions[0].(map[string]any)["lastTransitionTime"] = "2026-12-02T00:00:00Z"
	changed["metadata"].(map[string]any)["resourceVersion"] = "900"
	after, _ := encodeObserved(projectObserved(changed, paths))
	if string(before) != string(after) {
		t.Errorf("noise changed the projection:\n%s\nwas:\n%s", after, before)
	}

	conditions[0].(map[string]any)["status"] = "True"
	flipped, _ := encodeObserved(projectObserved(changed, paths))
	if string(flipped) == string(before) {
		t.Error("a condition's status changed and the projection did not")
	}
}

// A wider path and a narrower one inside it give the same result in either order.
func TestProjectObservedNestedPaths(t *testing.T) {
	a, _ := encodeObserved(projectObserved(decodeObject(t, liveCluster), []string{"status", "status.conditions"}))
	b, _ := encodeObserved(projectObserved(decodeObject(t, liveCluster), []string{"status.conditions", "status"}))
	if string(a) != string(b) {
		t.Errorf("order of paths changed the projection:\n%s\n---\n%s", a, b)
	}
	if !strings.Contains(string(a), "observedGeneration: 4") || !strings.Contains(string(a), "type: Ready") || strings.Contains(string(a), "lastTransitionTime") {
		t.Errorf("status was not copied whole with its conditions tidied:\n%s", a)
	}
}

func TestNormalizeObservedLeavesOtherLists(t *testing.T) {
	object := decodeObject(t, `
status:
  addresses:
    - type: InternalIP
      address: 10.0.0.1
    - type: InternalIP
      address: 10.0.0.2
  zones: [a, b]
`)
	got, _ := encodeObserved(projectObserved(object, []string{"status"}))
	// Two elements share a type, so this is not a list of conditions.
	if !strings.Contains(string(got), "- address: 10.0.0.1") || !strings.Contains(string(got), "- a\n") {
		t.Errorf("lists that are not conditions were rewritten:\n%s", got)
	}
}

// ConfigHub's path syntax: ?key=value picks a list element by one of its
// fields, and * every element. What is kept of a list stays a list, so the
// path that selected an element finds it in the result too.
func TestProjectObservedAssociativePaths(t *testing.T) {
	service := `
apiVersion: v1
kind: Service
metadata:
  name: traefik-private
  namespace: traefik
status:
  loadBalancer:
    ingress:
      - hostname: private.example.ts.net
      - ip: 100.64.0.7
        ipMode: VIP
        ports:
          - port: 443
            protocol: TCP
  conditions:
    - type: Ready
      status: "True"
      lastTransitionTime: "2026-12-01T10:00:00Z"
    - type: Degraded
      status: "False"
`
	for name, c := range map[string]struct {
		paths []string
		want  string
	}{
		"an element by one of its fields": {
			[]string{"status.loadBalancer.ingress.?ipMode=VIP.ip"},
			"status:\n  loadBalancer:\n    ingress:\n    - ip: 100.64.0.7\n      ipMode: VIP\n",
		},
		"a whole element": {
			[]string{"status.loadBalancer.ingress.?ipMode=VIP"},
			"status:\n  loadBalancer:\n    ingress:\n    - ip: 100.64.0.7\n      ipMode: VIP\n      ports:\n      - port: 443\n        protocol: TCP\n",
		},
		"one condition, without its timestamp": {
			[]string{"status.conditions.?type=Ready"},
			"status:\n  conditions:\n  - status: \"True\"\n    type: Ready\n",
		},
		"a field of every element": {
			[]string{"status.conditions.*.status"},
			"status:\n  conditions:\n  - status: \"True\"\n  - status: \"False\"\n",
		},
		"an element that is not there": {
			[]string{"status.conditions.?type=Absent.status", "status.missing.?a=b"},
			"",
		},
	} {
		got, err := encodeObserved(projectObserved(decodeObject(t, service), c.paths))
		if err != nil {
			t.Fatal(err)
		}
		want := "apiVersion: v1\nkind: Service\nmetadata:\n  name: traefik-private\n  namespace: traefik\n" + c.want
		if string(got) != want {
			t.Errorf("%s:\n%s\nwant:\n%s", name, got, want)
		}
		// The same path selects the same thing in the result.
		again, _ := encodeObserved(projectObserved(decodeObject(t, string(got)), c.paths))
		if string(again) != string(got) {
			t.Errorf("%s: projecting the result again changed it:\n%s", name, again)
		}
	}
}

func TestParseObserveSpec(t *testing.T) {
	spec, err := parseObserveSpec([]byte(`
configHub:
  configName: observe.yaml
space: " my-cluster-observed "
observe:
  - apiVersion: platform.example.com/v1alpha1
    kind: XCluster
    paths: [status.atProvider, status.conditions]
`))
	if err != nil {
		t.Fatal(err)
	}
	if len(spec.Observe) != 1 || spec.Observe[0].Kind != "XCluster" || len(spec.Observe[0].Paths) != 2 || spec.Observe[0].Where != "" || spec.Space != "my-cluster-observed" {
		t.Errorf("spec = %+v", spec)
	}

	for name, data := range map[string]string{
		"no kind":                   "observe:\n  - apiVersion: v1\n    paths: [status]\n",
		"no paths":                  "observe:\n  - apiVersion: v1\n    kind: Pod\n",
		"empty path":                "observe:\n  - apiVersion: v1\n    kind: Pod\n    paths: ['.']\n",
		"a Secret":                  "observe:\n  - apiVersion: v1\n    kind: Secret\n    paths: [data]\n",
		"a Secret, spelled loosely": "observe:\n  - apiVersion: v1\n    kind: secret\n    paths: [metadata.annotations]\n",
		"a Secret at a version":     "observe:\n  - apiVersion: v1beta1\n    kind: Secret\n    paths: [data]\n",
		"two rules for a type":      "observe:\n  - apiVersion: v1\n    kind: Pod\n    paths: [status]\n  - apiVersion: v1\n    kind: Pod\n    paths: [spec]\n",
		"unknown field":             "observe:\n  - apiVersion: v1\n    kind: Pod\n    path: [status]\n",
	} {
		if _, err := parseObserveSpec([]byte(data)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// An observed Unit is AppConfig/YAML, named by its configHub section. Its type
// is the resource's with /status after it, so nothing that selects Units by the
// resource's own type takes it for the Unit that declares the resource.
func TestWithObservedSchema(t *testing.T) {
	namespaced := withObservedSchema(map[string]any{
		"apiVersion": "autoscaling.k8s.io/v1", "kind": "VerticalPodAutoscaler",
		"metadata": map[string]any{"name": "frontend", "namespace": "shop"},
	})
	want := map[string]any{"configSchema": "autoscaling.k8s.io/v1/VerticalPodAutoscaler/status", "configName": "shop/frontend"}
	if got := namespaced["configHub"]; !reflect.DeepEqual(got, want) {
		t.Errorf("namespaced: got %v, want %v", got, want)
	}
	clusterScoped := withObservedSchema(map[string]any{
		"apiVersion": "v1", "kind": "Node", "metadata": map[string]any{"name": "node-1"},
	})
	want = map[string]any{"configSchema": "v1/Node/status", "configName": "/node-1"}
	if got := clusterScoped["configHub"]; !reflect.DeepEqual(got, want) {
		t.Errorf("cluster-scoped: got %v, want %v", got, want)
	}
	if _, ok := withObservedSchema(map[string]any{"kind": "Node"})["configHub"]; ok {
		t.Error("an object with no apiVersion or name was given a configHub section")
	}
}

func TestWithinTolerance(t *testing.T) {
	recommendation := func(lower, upper, cpu string) any {
		return map[string]any{"target": map[string]any{"memory": "1939879381", "cpu": "247m"},
			"lowerBound": map[string]any{"memory": lower}, "upperBound": map[string]any{"memory": upper, "cpu": cpu},
			"conditions": []any{map[string]any{"type": "RecommendationProvided", "status": "True"}}, "replicas": float64(2)}
	}
	written := recommendation("977035968", "3164591871", "442m")
	for _, tc := range []struct {
		name      string
		observed  any
		tolerance float64
		want      bool
	}{
		{"bounds drift a little", recommendation("977036392", "3164171408", "441m"), 0.05, true},
		{"the same quantity, written another way", recommendation("977035968", "3164591871", "0.442"), 0, true},
		{"an upper bound 10% lower", recommendation("977035968", "2848132683", "442m"), 0.05, false},
		{"any drift, with no tolerance", recommendation("977036392", "3164591871", "442m"), 0, false},
		{"a number that is not a quantity", map[string]any{"target": map[string]any{"memory": "1939879381", "cpu": "247m"},
			"lowerBound": map[string]any{"memory": "977035968"}, "upperBound": map[string]any{"memory": "3164591871", "cpu": "442m"},
			"conditions": []any{map[string]any{"type": "RecommendationProvided", "status": "True"}}, "replicas": float64(3)}, 0.5, false},
		{"a condition that changes", map[string]any{"target": map[string]any{"memory": "1939879381", "cpu": "247m"},
			"lowerBound": map[string]any{"memory": "977035968"}, "upperBound": map[string]any{"memory": "3164591871", "cpu": "442m"},
			"conditions": []any{map[string]any{"type": "RecommendationProvided", "status": "False"}}, "replicas": float64(2)}, 0.05, false},
		{"a field that appears", map[string]any{"target": map[string]any{"memory": "1939879381", "cpu": "247m"}}, 0.05, false},
	} {
		if got := withinTolerance(written, tc.observed, tc.tolerance); got != tc.want {
			t.Errorf("%s: withinTolerance = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestParseObserveSpecTolerance(t *testing.T) {
	rule := "space: observed\nobserve:\n  - apiVersion: autoscaling.k8s.io/v1\n    kind: VerticalPodAutoscaler\n    paths: [status.recommendation]\n"
	spec, err := parseObserveSpec([]byte(rule))
	if err != nil {
		t.Fatal(err)
	}
	if got := spec.Observe[0]; got.tolerance != 0.05 || got.maxAge != time.Hour {
		t.Errorf("defaults: tolerance %v, maxAge %v; want 0.05 and 1h", got.tolerance, got.maxAge)
	}
	if got := spec.Observe[0].minInterval; got != 0 {
		t.Errorf("minInterval %v unset, want 0, which the observer's default fills", got)
	}
	spec, err = parseObserveSpec([]byte(rule + "    tolerance: 0\n    maxAge: 10m\n    minInterval: 1h\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got := spec.Observe[0]; got.tolerance != 0 || got.maxAge != 10*time.Minute || got.minInterval != time.Hour {
		t.Errorf("set: tolerance %v, maxAge %v, minInterval %v; want 0, 10m and 1h", got.tolerance, got.maxAge, got.minInterval)
	}
	for _, bad := range []string{"    tolerance: 100\n", "    tolerance: -1\n", "    maxAge: soon\n", "    maxAge: 0s\n",
		"    minInterval: hourly\n", "    minInterval: -1m\n"} {
		if _, err := parseObserveSpec([]byte(rule + bad)); err == nil {
			t.Errorf("%q was accepted", strings.TrimSpace(bad))
		}
	}
}
