// Copyright (C) ConfigHub, Inc.
// SPDX-License-Identifier: MIT

package main

import (
	"strings"
	"testing"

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
    Ready:
      reason: Creating
      status: "False"
    Synced:
      reason: ReconcileSuccess
      status: "True"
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
	if !strings.Contains(string(a), "observedGeneration: 4") || !strings.Contains(string(a), "Ready:") {
		t.Errorf("status was not copied whole with its conditions keyed by type:\n%s", a)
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
		"no kind":              "observe:\n  - apiVersion: v1\n    paths: [status]\n",
		"no paths":             "observe:\n  - apiVersion: v1\n    kind: Pod\n",
		"empty path":           "observe:\n  - apiVersion: v1\n    kind: Pod\n    paths: ['.']\n",
		"a Secret":             "observe:\n  - apiVersion: v1\n    kind: Secret\n    paths: [data]\n",
		"two rules for a type": "observe:\n  - apiVersion: v1\n    kind: Pod\n    paths: [status]\n  - apiVersion: v1\n    kind: Pod\n    paths: [spec]\n",
		"unknown field":        "observe:\n  - apiVersion: v1\n    kind: Pod\n    path: [status]\n",
	} {
		if _, err := parseObserveSpec([]byte(data)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
