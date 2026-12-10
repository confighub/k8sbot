// Copyright (C) ConfigHub, Inc.
// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	goclientnew "github.com/confighub/sdk/core/openapi/goclient-new"
	"github.com/google/uuid"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/tools/cache"
)

var (
	xclusterGVK = schema.GroupVersionKind{Group: "platform.example.com", Version: "v1alpha1", Kind: "XCluster"}
	xclusterGVR = schema.GroupVersionResource{Group: "platform.example.com", Version: "v1alpha1", Resource: "xclusters"}
)

// fakeObserveHub is an in-memory ConfigHub: Units by Space, with their data.
type fakeObserveHub struct {
	mu     sync.Mutex
	spaces map[string]uuid.UUID
	units  map[uuid.UUID]*goclientnew.Unit
	data   map[uuid.UUID][]byte
	writes []string // slugs, in the order written
	fail   error
	// file is the observe file the observer under test reads. Every Unit
	// outside the Space "observed" is released to the Target.
	file string
}

// setFile writes the observe file: the Space "observed" and the given rules.
func (h *fakeObserveHub) setFile(t *testing.T, rules string) {
	t.Helper()
	if h.file == "" {
		h.file = filepath.Join(t.TempDir(), "observe.yaml")
	}
	if err := os.WriteFile(h.file, []byte("space: observed\n"+rules), 0o600); err != nil {
		t.Fatal(err)
	}
}

func newFakeObserveHub() *fakeObserveHub {
	return &fakeObserveHub{spaces: map[string]uuid.UUID{}, units: map[uuid.UUID]*goclientnew.Unit{}, data: map[uuid.UUID][]byte{}}
}

func (h *fakeObserveHub) space(slug string) uuid.UUID {
	if id, ok := h.spaces[slug]; ok {
		return id
	}
	h.spaces[slug] = uuid.New()
	return h.spaces[slug]
}

// put adds or replaces a Unit and its data.
func (h *fakeObserveHub) put(space, slug, data string, annotations map[string]string) *goclientnew.Unit {
	h.mu.Lock()
	defer h.mu.Unlock()
	spaceID := h.space(space)
	for _, unit := range h.units {
		if unit.SpaceID == spaceID && unit.Slug == slug {
			unit.Annotations = annotations
			unit.DataHash = fmt.Sprintf("%x", data)
			h.data[unit.UnitID] = []byte(data)
			return unit
		}
	}
	unit := &goclientnew.Unit{UnitID: uuid.New(), SpaceID: spaceID, SpaceSlug: space, Slug: slug,
		Annotations: annotations, DataHash: fmt.Sprintf("%x", data)}
	h.units[unit.UnitID] = unit
	h.data[unit.UnitID] = []byte(data)
	return unit
}

func (h *fakeObserveHub) targetID(context.Context) (uuid.UUID, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.fail != nil {
		return uuid.Nil, h.fail
	}
	return fakeTargetID, nil
}

var fakeTargetID = uuid.New()

// ruleUnits answers as ConfigHub does for the one where the tests use: the
// presence of an annotation.
func (h *fakeObserveHub) ruleUnits(_ context.Context, targetID uuid.UUID, rule observeRule) ([]goclientnew.Unit, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if targetID != fakeTargetID {
		return nil, fmt.Errorf("asked for another target")
	}
	var units []goclientnew.Unit
	for _, unit := range h.units {
		if unit.SpaceID == h.spaces["observed"] {
			continue
		}
		if !strings.Contains(string(h.data[unit.UnitID]), "kind: "+rule.Kind+"\n") {
			continue
		}
		if rule.WhereData != "" && !strings.Contains(string(h.data[unit.UnitID]), strings.TrimSuffix(strings.Replace(rule.WhereData, " = '", ": ", 1), "'")) {
			continue
		}
		switch rule.Where {
		case "":
		case "Annotations ? 'opt-in'":
			if _, ok := unit.Annotations["opt-in"]; !ok {
				continue
			}
		default:
			return nil, fmt.Errorf("invalid where %q", rule.Where)
		}
		units = append(units, *unit)
	}
	return units, nil
}

func (h *fakeObserveHub) findUnit(_ context.Context, spaceID uuid.UUID, slug string) (*goclientnew.Unit, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, unit := range h.units {
		if unit.SpaceID == spaceID && unit.Slug == slug {
			found := *unit
			return &found, nil
		}
	}
	return nil, nil
}

func (h *fakeObserveHub) unitData(_ context.Context, _, unitID uuid.UUID) ([]byte, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.data[unitID], nil
}

func (h *fakeObserveHub) findSpace(_ context.Context, slug string) (uuid.UUID, bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	id, ok := h.spaces[slug]
	return id, ok, nil
}

func (h *fakeObserveHub) createUnit(_ context.Context, spaceID uuid.UUID, unit goclientnew.Unit) (*goclientnew.Unit, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	unit.UnitID, unit.SpaceID = uuid.New(), spaceID
	h.units[unit.UnitID] = &unit
	created := unit
	return &created, nil
}

func (h *fakeObserveHub) writeUnitData(_ context.Context, _, unitID uuid.UUID, data []byte, _ string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.data[unitID] = data
	h.writes = append(h.writes, h.units[unitID].Slug)
	return nil
}

func (h *fakeObserveHub) writeCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.writes)
}

func (h *fakeObserveHub) observed(slug string) (*goclientnew.Unit, string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, unit := range h.units {
		if unit.SpaceID == h.spaces["observed"] && unit.Slug == slug {
			return unit, string(h.data[unit.UnitID])
		}
	}
	return nil, ""
}

const observeUnitData = `observe:
  - apiVersion: platform.example.com/v1alpha1
    kind: XCluster
    paths:
      - status.atProvider
      - status.conditions
`

const clusterUnitData = `apiVersion: platform.example.com/v1alpha1
kind: XCluster
metadata:
  name: team-a
spec:
  region: us-east-1
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: not-observed
`

func liveXCluster(name string, unitID uuid.UUID, ready string) *unstructured.Unstructured {
	object := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "platform.example.com/v1alpha1",
		"kind":       "XCluster",
		"metadata": map[string]any{
			"name": name,
			"annotations": map[string]any{
				originAnnotation: fmt.Sprintf(`{"spaceId":"s","spaceSlug":"dev","unitId":"%s","unitSlug":"cluster","revisionNum":3}`, unitID),
			},
		},
		"status": map[string]any{
			"atProvider": map[string]any{"endpoint": "https://team-a.example.com"},
			"conditions": []any{
				map[string]any{"type": "Ready", "status": ready, "lastTransitionTime": "2026-12-01T10:00:00Z"},
			},
		},
	}}
	return object
}

func newTestObserver(t *testing.T, hub *fakeObserveHub, objects ...runtime.Object) (*observer, *dynamicfake.FakeDynamicClient) {
	t.Helper()
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{xclusterGVR: "XClusterList"}, objects...)
	mapper := meta.NewDefaultRESTMapper(nil)
	mapper.AddSpecific(xclusterGVK, xclusterGVR, xclusterGVR.GroupVersion().WithResource("xcluster"), meta.RESTScopeRoot)
	o := buildObserver(hub, dyn, mapper, hub.file)
	o.settle, o.minInterval = 10*time.Millisecond, 0
	return o, dyn
}

func waitFor(t *testing.T, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestObservePlan(t *testing.T) {
	hub := newFakeObserveHub()
	cluster := hub.put("dev", "cluster", clusterUnitData, nil)
	other := hub.put("prod", "cluster", strings.Replace(clusterUnitData, "team-a", "team-b", 1), map[string]string{"opt-in": ""})

	// A file with no rule observes nothing; a file that is not there, or not
	// understood, is an error, which keeps the watches there are.
	hub.setFile(t, "")
	o, _ := newTestObserver(t, hub)
	if targets, _, err := o.plan(context.Background()); err != nil || len(targets) != 0 {
		t.Fatalf("no rule: targets = %v, err = %v; want none", targets, err)
	}
	hub.setFile(t, "observe: {}\n")
	if _, _, err := o.plan(context.Background()); err == nil {
		t.Fatal("a malformed file was accepted")
	}
	missing := buildObserver(hub, nil, nil, filepath.Join(t.TempDir(), "absent.yaml"))
	if _, _, err := missing.plan(context.Background()); err == nil {
		t.Fatal("a missing file was accepted")
	}

	// Every Unit released to the Target that holds the type.
	hub.setFile(t, observeUnitData)
	targets, space, err := o.plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if space != "observed" {
		t.Errorf("space = %q", space)
	}
	if len(targets) != 2 || targets[0].UnitID != cluster.UnitID || targets[1].UnitID != other.UnitID {
		t.Fatalf("targets = %v, want the XCluster of dev/cluster and of prod/cluster", targets)
	}

	// A where narrows the rule to the Units it matches.
	hub.setFile(t, observeUnitData+"    where: Annotations ? 'opt-in'\n")
	if targets, _, err = o.plan(context.Background()); err != nil || len(targets) != 1 || targets[0].Name != "team-b" {
		t.Fatalf("with a where: targets = %v, err = %v; want team-b only", targets, err)
	}
	// So does a whereData, by what the Units hold: "key = 'value'" in this fake.
	hub.setFile(t, observeUnitData+"    whereData: name = 'team-b'\n")
	if targets, _, err = o.plan(context.Background()); err != nil || len(targets) != 1 || targets[0].Name != "team-b" {
		t.Fatalf("with a whereData: targets = %v, err = %v; want team-b only", targets, err)
	}
	// One ConfigHub refuses drops the rule and is not an error of the plan.
	hub.setFile(t, observeUnitData+"    where: nonsense\n")
	if targets, _, err = o.plan(context.Background()); err != nil || len(targets) != 0 {
		t.Fatalf("with a refused where: targets = %v, err = %v; want none", targets, err)
	}

	hub.setFile(t, observeUnitData)
	targets, _, _ = o.plan(context.Background())
	got := targets[0]
	if got.Kind != "XCluster" || got.Name != "team-a" || got.UnitID != cluster.UnitID || got.SpaceSlug != "dev" || len(got.Paths) != 2 {
		t.Errorf("target = %+v", got)
	}
	if slug := got.observedSlug(false); slug != "xcluster.team-a" {
		t.Errorf("observed slug = %q", slug)
	}
}

func TestObservedSlug(t *testing.T) {
	namespaced := observeTarget{APIVersion: "cert-manager.io/v1", Kind: "Certificate", Namespace: "traefik", Name: "int-wildcard"}
	if got := namespaced.observedSlug(false); got != "certificate.traefik.int-wildcard" {
		t.Errorf("slug = %q", got)
	}
	if got := namespaced.observedSlug(true); got != "certificate.cert-manager.io.traefik.int-wildcard" {
		t.Errorf("slug with its group = %q", got)
	}
	core := observeTarget{APIVersion: "v1", Kind: "Service", Namespace: "web", Name: "api"}
	if got := core.observedSlug(true); got != "service.core.web.api" {
		t.Errorf("slug of a core kind with its group = %q", got)
	}

	long := observeTarget{Kind: "XCluster", Namespace: strings.Repeat("n", 63), Name: strings.Repeat("a", 100)}
	other := long
	other.Name = strings.Repeat("a", 99) + "b"
	if len(long.observedSlug(false)) > slugMaxLength {
		t.Errorf("slug is %d characters", len(long.observedSlug(false)))
	}
	if long.observedSlug(false) == other.observedSlug(false) {
		t.Error("two resources share a shortened slug")
	}
}

// A kind of the same name in another API group has taken the slug: this one's
// Unit carries its group, and the other's is left alone.
func TestObserveSlugTakenByAnotherGroup(t *testing.T) {
	hub := newFakeObserveHub()
	hub.setFile(t, observeUnitData)
	cluster := hub.put("dev", "cluster", clusterUnitData, nil)
	taken := hub.put("observed", "xcluster.team-a", "other: data\n",
		map[string]string{observedResourceAnnotation: "other.example.com/v1/XCluster team-a"})
	o, _ := newTestObserver(t, hub, liveXCluster("team-a", cluster.UnitID, "True"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go o.runWorker(ctx)
	defer o.queue.ShutDown()
	o.refresh(ctx)

	waitFor(t, "the write", func() bool { return hub.writeCount() == 1 })
	if unit, _ := hub.observed("xcluster.platform.example.com.team-a"); unit == nil {
		t.Error("no observed unit carrying the group was created")
	}
	if _, data := hub.observed("xcluster.team-a"); data != "other: data\n" || taken == nil {
		t.Errorf("the other resource's unit was written: %q", data)
	}
}

// The whole path: the annotated Unit is found, its resource watched, the
// selected fields written once, written again when they change, and not when
// only noise does.
func TestObserveWritesChanges(t *testing.T) {
	hub := newFakeObserveHub()
	hub.space("observed")
	hub.setFile(t, observeUnitData)
	cluster := hub.put("dev", "cluster", clusterUnitData, nil)
	o, dyn := newTestObserver(t, hub, liveXCluster("team-a", cluster.UnitID, "False"))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go o.runWorker(ctx)
	defer o.queue.ShutDown()
	o.refresh(ctx)

	waitFor(t, "the first write", func() bool { return hub.writeCount() == 1 })
	unit, data := hub.observed("xcluster.team-a")
	if unit == nil {
		t.Fatal("no observed unit was created")
	}
	if unit.ToolchainType != observedToolchain || unit.Labels["ObservedUnit"] != "cluster" || unit.Labels["ObservedSpace"] != "dev" ||
		unit.Annotations["confighub.com/observed-unit-id"] != cluster.UnitID.String() {
		t.Errorf("observed unit = %+v", unit)
	}
	want := `configHub:
  configName: /team-a
  configSchema: platform.example.com/v1alpha1/XCluster/status
apiVersion: platform.example.com/v1alpha1
kind: XCluster
metadata:
  name: team-a
status:
  atProvider:
    endpoint: https://team-a.example.com
  conditions:
  - status: "False"
    type: Ready
`
	if data != want {
		t.Errorf("observed data:\n%s\nwant:\n%s", data, want)
	}

	// Noise only: a new transition time and a field no path selects.
	noisy := liveXCluster("team-a", cluster.UnitID, "False")
	_ = unstructured.SetNestedField(noisy.Object, int64(9), "status", "observedGeneration")
	conditions, _, _ := unstructured.NestedSlice(noisy.Object, "status", "conditions")
	conditions[0].(map[string]any)["lastTransitionTime"] = "2026-12-03T00:00:00Z"
	_ = unstructured.SetNestedSlice(noisy.Object, conditions, "status", "conditions")
	if _, err := dyn.Resource(xclusterGVR).Update(ctx, noisy, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	// A real change, after it: one more write, which shows the noisy update was
	// read and written nothing.
	if _, err := dyn.Resource(xclusterGVR).Update(ctx, liveXCluster("team-a", cluster.UnitID, "True"), metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the write of the change", func() bool {
		_, data := hub.observed("xcluster.team-a")
		return strings.Contains(data, `status: "True"`)
	})
	time.Sleep(100 * time.Millisecond)
	if got := hub.writeCount(); got != 2 {
		t.Errorf("%d writes, want 2: one at first sight and one for the change", got)
	}
}

// A restart finds the Unit an earlier run wrote and, when the object has not
// changed, writes nothing.
func TestObserveRestartWritesNothing(t *testing.T) {
	hub := newFakeObserveHub()
	hub.space("observed")
	hub.setFile(t, observeUnitData)
	cluster := hub.put("dev", "cluster", clusterUnitData, nil)

	for run := 0; run < 2; run++ {
		o, _ := newTestObserver(t, hub, liveXCluster("team-a", cluster.UnitID, "True"))
		ctx, cancel := context.WithCancel(context.Background())
		go o.runWorker(ctx)
		o.refresh(ctx)
		if run == 0 {
			waitFor(t, "the first write", func() bool { return hub.writeCount() == 1 })
		} else {
			time.Sleep(200 * time.Millisecond)
		}
		o.queue.ShutDown()
		o.stopAll()
		cancel()
	}
	if got := hub.writeCount(); got != 1 {
		t.Errorf("%d writes across a restart, want 1", got)
	}
}

// Taking a rule away stops its watches; a failure to ask ConfigHub
// keeps the watches there are.
func TestObserveReconcile(t *testing.T) {
	hub := newFakeObserveHub()
	hub.space("observed")
	hub.setFile(t, observeUnitData)
	cluster := hub.put("dev", "cluster", clusterUnitData, nil)
	o, _ := newTestObserver(t, hub, liveXCluster("team-a", cluster.UnitID, "True"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer o.stopAll()

	o.refresh(ctx)
	if o.watchCount() != 1 {
		t.Fatalf("%d watches, want 1", o.watchCount())
	}

	hub.fail = fmt.Errorf("unavailable")
	o.refresh(ctx)
	if o.watchCount() != 1 {
		t.Errorf("%d watches after a failed refresh, want the 1 there was", o.watchCount())
	}
	hub.fail = nil

	// A type the observe Unit no longer lists.
	hub.setFile(t, "observe:\n  - apiVersion: apps/v1\n    kind: Deployment\n    paths: [status]\n")
	o.refresh(ctx)
	if o.watchCount() != 0 {
		t.Errorf("%d watches after the rule was removed, want 0", o.watchCount())
	}

	hub.setFile(t, observeUnitData)
	o.refresh(ctx)
	if o.watchCount() != 1 {
		t.Errorf("%d watches after the rule came back, want 1", o.watchCount())
	}
	// A file that can no longer be understood keeps them too.
	if err := os.WriteFile(hub.file, []byte("observe: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	o.refresh(ctx)
	if o.watchCount() != 1 {
		t.Errorf("%d watches after the file became malformed, want the 1 there was", o.watchCount())
	}
	hub.setFile(t, "observe: []\n")
	o.refresh(ctx)
	if o.watchCount() != 0 {
		t.Errorf("%d watches after the rules were emptied, want 0", o.watchCount())
	}
}

// A Secret is never watched or written, even when a target for one gets past
// the reading of the rules.
func TestObserveNeverSecrets(t *testing.T) {
	hub := newFakeObserveHub()
	hub.space("observed")
	hub.setFile(t, "")
	secretGVK := schema.GroupVersionKind{Version: "v1", Kind: "Secret"}
	secretGVR := schema.GroupVersionResource{Version: "v1", Resource: "secrets"}
	live := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Secret",
		"metadata": map[string]any{"name": "credentials", "namespace": "app"},
		"data":     map[string]any{"password": "c2VjcmV0"},
	}}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{secretGVR: "SecretList"}, live)
	mapper := meta.NewDefaultRESTMapper(nil)
	mapper.AddSpecific(secretGVK, secretGVR, secretGVR.GroupVersion().WithResource("secret"), meta.RESTScopeNamespace)
	o := buildObserver(hub, dyn, mapper, hub.file)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer o.stopAll()

	target := observeTarget{APIVersion: "v1", Kind: "Secret", Namespace: "app", Name: "credentials",
		Paths: []string{"data"}, SpaceSlug: "dev", UnitSlug: "credentials", UnitID: uuid.New()}
	o.reconcile(ctx, []observeTarget{target})
	if o.watchCount() != 0 {
		t.Fatalf("%d watches of a Secret, want none", o.watchCount())
	}

	// And one that reached a watch all the same is not written.
	store := cache.NewStore(cache.MetaNamespaceKeyFunc)
	_ = store.Add(live)
	o.mu.Lock()
	o.space = "observed"
	o.targets[target.key()] = target
	o.watches[target.key()] = &observeWatch{informer: storeOnly{store}, stop: func() {}}
	o.mu.Unlock()
	if err := o.report(ctx, target.key()); err != nil {
		t.Fatal(err)
	}
	if hub.writeCount() != 0 || len(hub.units) != 0 {
		t.Errorf("a Secret was written: %d writes, %d units", hub.writeCount(), len(hub.units))
	}
}

// storeOnly is a watch's informer reduced to its store.
type storeOnly struct{ store cache.Store }

func (s storeOnly) GetStore() cache.Store { return s.store }

func TestMirroredBy(t *testing.T) {
	target := observeTarget{APIVersion: "cert-manager.io/v1", Kind: "Certificate", Namespace: "traefik", Name: "int-wildcard"}
	unit := func(resource string) *goclientnew.Unit {
		return &goclientnew.Unit{Annotations: map[string]string{observedResourceAnnotation: resource}}
	}
	for resource, want := range map[string]bool{
		"cert-manager.io/v1/Certificate traefik/int-wildcard":      true,
		"cert-manager.io/v1beta1/Certificate traefik/int-wildcard": true, // the version moved
		"other.example.com/v1/Certificate traefik/int-wildcard":    false,
		"cert-manager.io/v1/Issuer traefik/int-wildcard":           false,
		"cert-manager.io/v1/Certificate web/int-wildcard":          false,
		"cert-manager.io/v1/Certificate int-wildcard":              false,
		"": false,
	} {
		if got := target.mirroredBy(unit(resource)); got != want {
			t.Errorf("mirroredBy(%q) = %v, want %v", resource, got, want)
		}
	}
	core := observeTarget{APIVersion: "v1", Kind: "Service", Name: "api"}
	if !core.mirroredBy(unit("v1/Service api")) || core.mirroredBy(unit("example.com/v1/Service api")) {
		t.Error("a core kind is not told from one of the same name in a group")
	}
}

// When the short slug and the one with the group are both another resource's,
// nothing is written: neither Unit is this resource's to overwrite.
func TestObserveBothSlugsTaken(t *testing.T) {
	hub := newFakeObserveHub()
	hub.setFile(t, observeUnitData)
	cluster := hub.put("dev", "cluster", clusterUnitData, nil)
	other := map[string]string{observedResourceAnnotation: "other.example.com/v1/XCluster team-a"}
	hub.put("observed", "xcluster.team-a", "other: data\n", other)
	hub.put("observed", "xcluster.platform.example.com.team-a", "another: data\n", other)
	o, _ := newTestObserver(t, hub, liveXCluster("team-a", cluster.UnitID, "True"))
	o.refresh(context.Background())
	defer o.stopAll()
	var key string
	for key = range o.targets {
	}
	waitFor(t, "the object", func() bool {
		return len(o.watches[key].informer.GetStore().List()) == 1
	})

	if err := o.report(context.Background(), key); err == nil {
		t.Error("report wrote, or said nothing, with both units taken")
	}
	if hub.writeCount() != 0 {
		t.Errorf("%d writes over other resources' units", hub.writeCount())
	}
}

// A file that names another Space writes every observed resource there at
// once, not as each next changes.
func TestObserveSpaceChange(t *testing.T) {
	hub := newFakeObserveHub()
	hub.space("observed")
	elsewhere := hub.space("elsewhere")
	hub.setFile(t, observeUnitData)
	cluster := hub.put("dev", "cluster", clusterUnitData, nil)
	o, _ := newTestObserver(t, hub, liveXCluster("team-a", cluster.UnitID, "True"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go o.runWorker(ctx)
	defer o.queue.ShutDown()
	o.refresh(ctx)
	waitFor(t, "the first write", func() bool { return hub.writeCount() == 1 })

	if err := os.WriteFile(hub.file, []byte("space: elsewhere\n"+observeUnitData), 0o600); err != nil {
		t.Fatal(err)
	}
	o.refresh(ctx)
	waitFor(t, "the write to the new space", func() bool {
		hub.mu.Lock()
		defer hub.mu.Unlock()
		for _, unit := range hub.units {
			if unit.SpaceID == elsewhere && unit.Slug == "xcluster.team-a" {
				return true
			}
		}
		return false
	})
}

func TestPickObserved(t *testing.T) {
	unitID := uuid.New()
	target := observeTarget{Kind: "XCluster", Name: "team-a", UnitID: unitID}
	mine := liveXCluster("team-a", unitID, "True")
	theirs := liveXCluster("team-a", uuid.New(), "True")
	unstamped := liveXCluster("team-a", unitID, "True")
	unstamped.SetAnnotations(nil)

	if got := pickObserved([]any{theirs, mine}, target); got != mine {
		t.Error("did not pick the object stamped with the target's Unit")
	}
	if got := pickObserved([]any{theirs}, target); got != nil {
		t.Error("picked an object stamped with another Unit")
	}
	if got := pickObserved([]any{unstamped}, target); got != unstamped {
		t.Error("did not take an unstamped object on its name")
	}
	if got := pickObserved([]any{liveXCluster("other", unitID, "True")}, target); got != nil {
		t.Error("picked an object of another name")
	}
}

// A quantity that moves within the rule's tolerance waits, for a larger move
// or the rule's maxAge; one that moves further is written at once.
func TestObserveTolerance(t *testing.T) {
	hub := newFakeObserveHub()
	hub.space("observed")
	hub.setFile(t, observeUnitData+"    tolerance: 5\n    maxAge: 500ms\n")
	cluster := hub.put("dev", "cluster", clusterUnitData, nil)
	withMemory := func(memory string) *unstructured.Unstructured {
		object := liveXCluster("team-a", cluster.UnitID, "True")
		_ = unstructured.SetNestedField(object.Object, memory, "status", "atProvider", "memory")
		return object
	}
	o, dyn := newTestObserver(t, hub, withMemory("1000Mi"))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go o.runWorker(ctx)
	defer o.queue.ShutDown()
	o.refresh(ctx)
	waitFor(t, "the first write", func() bool { return hub.writeCount() == 1 })

	written := func() string {
		_, data := hub.observed("xcluster.team-a")
		return data
	}
	// 2% more: held.
	if _, err := dyn.Resource(xclusterGVR).Update(ctx, withMemory("1020Mi"), metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	if got := hub.writeCount(); got != 1 {
		t.Fatalf("%d writes after a 2%% change, want it held", got)
	}
	// 20% more than what was written: written at once.
	if _, err := dyn.Resource(xclusterGVR).Update(ctx, withMemory("1200Mi"), metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the write of a 20% change", func() bool { return strings.Contains(written(), "memory: 1200Mi") })
	// 1% more: held, then written once maxAge has passed, with nothing else
	// changing.
	if _, err := dyn.Resource(xclusterGVR).Update(ctx, withMemory("1212Mi"), metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	if strings.Contains(written(), "memory: 1212Mi") {
		t.Fatal("a 1% change was written before maxAge")
	}
	waitFor(t, "the held change, after maxAge", func() bool { return strings.Contains(written(), "memory: 1212Mi") })
	if got := hub.writeCount(); got != 3 {
		t.Errorf("%d writes, want 3: at first sight, the 20%% change, and the held one", got)
	}
}

// A rule's minInterval spaces its writes: a change within it, of any kind, is
// written when the interval is up, as the object then is.
func TestObserveMinInterval(t *testing.T) {
	hub := newFakeObserveHub()
	hub.space("observed")
	hub.setFile(t, observeUnitData+"    minInterval: 500ms\n")
	cluster := hub.put("dev", "cluster", clusterUnitData, nil)
	o, dyn := newTestObserver(t, hub, liveXCluster("team-a", cluster.UnitID, "False"))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go o.runWorker(ctx)
	defer o.queue.ShutDown()
	o.refresh(ctx)
	waitFor(t, "the first write", func() bool { return hub.writeCount() == 1 })

	if _, err := dyn.Resource(xclusterGVR).Update(ctx, liveXCluster("team-a", cluster.UnitID, "True"), metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	if got := hub.writeCount(); got != 1 {
		t.Fatalf("%d writes within minInterval, want the change held", got)
	}
	waitFor(t, "the held change, after minInterval", func() bool {
		_, data := hub.observed("xcluster.team-a")
		return strings.Contains(data, `status: "True"`)
	})
	if got := hub.writeCount(); got != 2 {
		t.Errorf("%d writes, want 2", got)
	}
}
