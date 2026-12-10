// Copyright (C) ConfigHub, Inc.
// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/confighub/k8sbot/kube"
	"github.com/confighub/sdk/core/cubapi"
	goclientnew "github.com/confighub/sdk/core/openapi/goclient-new"
	"github.com/google/uuid"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/restmapper"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/yaml"
)

const (
	// observedToolchain is the toolchain of the Units k8sbot writes: plain YAML
	// that ConfigHub consumes itself, so they are in no Release.
	observedToolchain = "AppConfig/YAML"

	// observeRefresh is how often k8sbot reads its observe file again and asks
	// ConfigHub which Units its rules cover; a published Release also asks at
	// once.
	observeRefresh = time.Minute
	// observeSettle coalesces the burst of updates a controller writes while it
	// reconciles into one read of the object.
	observeSettle = 5 * time.Second
	// observeMinInterval is the least time between two writes of one observed
	// Unit, so a field that flaps makes a Revision at most this often, unless
	// the rule sets its own minInterval.
	observeMinInterval = 30 * time.Second
	// observeResync bounds how long a missed watch event can leave an observed
	// Unit stale.
	observeResync = 10 * time.Minute
	// observeMaxResources caps how many resources one k8sbot watches. Each is its
	// own watch, by name; past the cap the rest are named in the log and skipped.
	observeMaxResources = 500
	// slugMaxLength is the longest slug ConfigHub accepts.
	slugMaxLength = 128
)

// observeTarget is one resource k8sbot observes: where it is on the cluster,
// which fields to copy, and the Unit that declares it.
type observeTarget struct {
	APIVersion, Kind string
	Namespace, Name  string
	Paths            []string
	// Tolerance and MaxAge are the rule's: how far a quantity may move before it
	// is written, as a fraction, and how long such a change may wait.
	// MinInterval is the least time between two writes.
	Tolerance   float64
	MaxAge      time.Duration
	MinInterval time.Duration

	SpaceID, UnitID     uuid.UUID
	SpaceSlug, UnitSlug string
}

// key identifies the watch a target needs: the declaring Unit and the object.
// The paths and the tolerance are not part of it, so changing them keeps the watch.
func (t observeTarget) key() string {
	return strings.Join([]string{t.UnitID.String(), t.APIVersion, t.Kind, t.Namespace, t.Name}, "|")
}

func (t observeTarget) String() string {
	name := t.Name
	if t.Namespace != "" {
		name = t.Namespace + "/" + name
	}
	return fmt.Sprintf("%s %s of %s/%s", t.Kind, name, t.SpaceSlug, t.UnitSlug)
}

var notSlugChars = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// observedSlug is the slug of the Unit a target is written to, in the observed
// Space: <kind>.<namespace>.<name>, lowercased, without the namespace for a
// cluster-scoped resource. That names a resource on one cluster, which is what
// an observed Space holds; the Unit that declares it is in the observed Unit's
// labels. withGroup adds the API group after the kind, for a kind another group
// has too. One too long for a slug ends in a hash of the whole.
func (t observeTarget) observedSlug(withGroup bool) string {
	parts := []string{t.Kind}
	if withGroup {
		if group := schema.FromAPIVersionAndKind(t.APIVersion, t.Kind).Group; group != "" {
			parts = append(parts, group)
		} else {
			parts = append(parts, "core")
		}
	}
	if t.Namespace != "" {
		parts = append(parts, t.Namespace)
	}
	parts = append(parts, t.Name)
	slug := strings.Trim(notSlugChars.ReplaceAllString(strings.ToLower(strings.Join(parts, ".")), "-"), "-._")
	if len(slug) <= slugMaxLength {
		return slug
	}
	sum := sha256.Sum256([]byte(slug))
	suffix := hex.EncodeToString(sum[:4])
	return strings.TrimRight(slug[:slugMaxLength-len(suffix)-1], "-._") + "-" + suffix
}

// observedResource names a target's resource, type and all, in the annotation
// that says which resource an observed Unit mirrors.
func (t observeTarget) observedResource() string {
	if t.Namespace != "" {
		return t.APIVersion + "/" + t.Kind + " " + t.Namespace + "/" + t.Name
	}
	return t.APIVersion + "/" + t.Kind + " " + t.Name
}

const observedResourceAnnotation = "confighub.com/observed-resource"

// mirroredBy reports whether an observed Unit is the target's: its annotation
// names the same resource. The version is not compared, so a resource whose
// apiVersion moves from v1beta1 to v1 keeps its Unit, and the Links and
// filters that read it. A Unit with no such annotation is not k8sbot's.
func (t observeTarget) mirroredBy(unit *goclientnew.Unit) bool {
	typeAndKind, name, found := strings.Cut(unit.Annotations[observedResourceAnnotation], " ")
	if !found {
		return false
	}
	wantName := t.Name
	if t.Namespace != "" {
		wantName = t.Namespace + "/" + t.Name
	}
	i := strings.LastIndex(typeAndKind, "/")
	if i < 0 || name != wantName || typeAndKind[i+1:] != t.Kind {
		return false
	}
	return schema.FromAPIVersionAndKind(typeAndKind[:i], t.Kind).Group == schema.FromAPIVersionAndKind(t.APIVersion, t.Kind).Group
}

// observeHub is what the observer asks of ConfigHub. hubObserver is the real
// one.
type observeHub interface {
	// targetID resolves the Target k8sbot runs for.
	targetID(ctx context.Context) (uuid.UUID, error)
	// ruleUnits lists the Units released to the Target that hold a resource of
	// the rule's type and match the rule's where and whereData, if it has them.
	ruleUnits(ctx context.Context, targetID uuid.UUID, rule observeRule) ([]goclientnew.Unit, error)
	// findUnit returns the Unit of that slug in the Space, or nil.
	findUnit(ctx context.Context, spaceID uuid.UUID, slug string) (*goclientnew.Unit, error)
	unitData(ctx context.Context, spaceID, unitID uuid.UUID) ([]byte, error)
	findSpace(ctx context.Context, slug string) (uuid.UUID, bool, error)
	createUnit(ctx context.Context, spaceID uuid.UUID, unit goclientnew.Unit) (*goclientnew.Unit, error)
	writeUnitData(ctx context.Context, spaceID, unitID uuid.UUID, data []byte, description string) error
}

// observer copies selected fields of live resources, typically their status,
// into ConfigHub Units.
//
// Which fields of which resource types is k8sbot's own configuration: the
// observe file (OBSERVE_CONFIG_FILE), read again at every refresh, lists
// resource types, the fields to copy from each, and optionally a filter on
// Units. Which resources is decided by the configuration in ConfigHub: every
// resource of a listed type that a Unit released to k8sbot's Target declares,
// in a Unit the filter matches, is watched, by name, on the cluster k8sbot runs
// in. Nothing else is watched: no type the file does not list, and no object no
// Unit declares. k8sbot reads those Units with the grants it has on the Target.
//
// Each observed resource is written to its own Unit in the Space the file names: the
// resource's identity and the selected fields, in the resource's own shape, as
// AppConfig/YAML, with the configHub section that names its type and name
// (withObservedSchema). k8sbot writes there and only reads the deployment Spaces. A
// write happens only when the selected fields changed, so a Revision of an
// observed Unit is a change of what was observed. An observed Unit is left as
// it is when its resource is deleted or no longer observed.
//
// Like live status, it is best-effort feedback: a failure is logged and tried
// again at the next refresh or change.
type observer struct {
	hub    observeHub
	dyn    dynamic.Interface
	mapper meta.RESTMapper
	// file is the path of the observe file.
	file string

	settle, minInterval time.Duration

	queue workqueue.TypedDelayingInterface[string]
	kick  chan struct{}

	// mu guards targets, watches and space, which the refresh loop writes and the
	// worker reads.
	mu      sync.Mutex
	targets map[string]observeTarget
	watches map[string]*observeWatch
	// space is the slug of the Space observed Units are written to, as the
	// file last read names it.
	space string

	// The rest belongs to one goroutine each. The refresh loop: sources, warned.
	// The worker: observedSpace, observedSpaceID, written.
	sources         map[uuid.UUID]observeSource
	warned          map[string]bool
	observedSpace   string
	observedSpaceID uuid.UUID
	written         map[string]observedWrite
}

// observeWatch is one running watch.
type observeWatch struct {
	// informer is the watch's informer; only its store is read.
	informer interface{ GetStore() cache.Store }
	stop     context.CancelFunc
}

// observeSource caches what was read of a Unit's data, for as long as its
// DataHash stays the same.
type observeSource struct {
	dataHash  string
	resources []observedResource
}

// observedWrite is the last write of one observed Unit.
type observedWrite struct {
	unitID    uuid.UUID
	slug      string
	signature string
	// observed is what was written, decoded, for the tolerance to compare with.
	observed any
	at       time.Time
}

// observedResource names one resource in a Unit's data.
type observedResource struct {
	APIVersion, Kind, Namespace, Name string
}

// newObserver builds the observer against the cluster k8sbot runs in.
func newObserver(cfg config, hub *cubapi.Client) (*observer, error) {
	restConfig, err := kube.RestConfig()
	if err != nil {
		return nil, err
	}
	dyn, err := dynamic.NewForConfig(restConfig)
	if err != nil {
		return nil, err
	}
	disco, err := discovery.NewDiscoveryClientForConfig(restConfig)
	if err != nil {
		return nil, err
	}
	mapper := restmapper.NewDeferredDiscoveryRESTMapper(memory.NewMemCacheClient(disco))
	return buildObserver(hubObserver{client: hub, targetRef: cfg.Target}, dyn, mapper, cfg.ObserveFile), nil
}

func buildObserver(hub observeHub, dyn dynamic.Interface, mapper meta.RESTMapper, file string) *observer {
	return &observer{
		hub:         hub,
		dyn:         dyn,
		mapper:      mapper,
		file:        file,
		settle:      observeSettle,
		minInterval: observeMinInterval,
		queue:       workqueue.NewTypedDelayingQueue[string](),
		kick:        make(chan struct{}, 1),
		targets:     map[string]observeTarget{},
		watches:     map[string]*observeWatch{},
		sources:     map[uuid.UUID]observeSource{},
		warned:      map[string]bool{},
		written:     map[string]observedWrite{},
	}
}

// Kick asks for a refresh now rather than at the next interval. It never
// blocks: a refresh already asked for covers this one.
func (o *observer) Kick() {
	select {
	case o.kick <- struct{}{}:
	default:
	}
}

// Run refreshes what to observe, at start, every observeRefresh and on Kick,
// and writes what the watches see, until ctx is done.
func (o *observer) Run(ctx context.Context) error {
	defer o.stopAll()
	go func() {
		<-ctx.Done()
		o.queue.ShutDown()
	}()
	go o.runWorker(ctx)

	ticker := time.NewTicker(observeRefresh)
	defer ticker.Stop()
	for {
		o.refresh(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		case <-o.kick:
		}
	}
}

// refresh reads what to observe and brings the watches in line. When the file
// cannot be read or ConfigHub cannot be asked, the watches stay as they are.
func (o *observer) refresh(ctx context.Context) {
	targets, space, err := o.plan(ctx)
	moved := false
	if err == nil {
		o.mu.Lock()
		moved = o.space != "" && o.space != space
		o.space = space
		o.mu.Unlock()
	}
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("[WARN] k8sbot: observe: reading what to observe failed, keeping the %d current watches: %v", o.watchCount(), err)
		}
		return
	}
	o.reconcile(ctx, targets)
	if moved {
		// The file names another Space, which holds none of the observed Units
		// yet: write them all there now, not as each object next changes.
		o.mu.Lock()
		for key := range o.watches {
			o.queue.Add(key)
		}
		o.mu.Unlock()
	}
}

func (o *observer) watchCount() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.watches)
}

// warnOnce logs a problem with what a Unit asks for once, until it changes,
// rather than at every refresh.
func (o *observer) warnOnce(seen map[string]bool, subject, format string, args ...any) {
	message := fmt.Sprintf(format, args...)
	seen[subject+"\x00"+message] = true
	if o.warned[subject+"\x00"+message] {
		return
	}
	log.Printf("[WARN] k8sbot: observe: %s: %s", subject, message)
}

// plan reads the observe file and returns the resources to observe, in a
// stable order, and the Space to write them to. A file that names no Space or
// no rule gives none, with a warning. An error means the file could not be
// read or understood, or ConfigHub could not be asked.
func (o *observer) plan(ctx context.Context) ([]observeTarget, string, error) {
	data, err := os.ReadFile(o.file)
	if err != nil {
		return nil, "", fmt.Errorf("read the observe file: %w", err)
	}
	spec, err := parseObserveSpec(data)
	if err != nil {
		return nil, "", fmt.Errorf("the observe file %s: %w", o.file, err)
	}
	seenWarnings := map[string]bool{}
	seenSources := map[uuid.UUID]bool{}
	finish := func(targets []observeTarget) ([]observeTarget, string, error) {
		o.warned = seenWarnings
		for id := range o.sources {
			if !seenSources[id] {
				delete(o.sources, id)
			}
		}
		return targets, spec.Space, nil
	}
	if spec.Space == "" || len(spec.Observe) == 0 {
		o.warnOnce(seenWarnings, o.file, "names no space or no rule under observe; nothing is observed")
		return finish(nil)
	}
	targetID, err := o.hub.targetID(ctx)
	if err != nil {
		return nil, "", fmt.Errorf("resolve the target: %w", err)
	}

	var targets []observeTarget
	for _, rule := range spec.Observe {
		minInterval := rule.minInterval
		if minInterval == 0 {
			minInterval = o.minInterval
		}
		units, err := o.hub.ruleUnits(ctx, targetID, rule)
		if err != nil {
			if ctx.Err() != nil {
				return nil, "", ctx.Err()
			}
			// A where ConfigHub refuses is the rule's fault, and the other rules
			// still stand. An outage fails the Target lookup above first.
			o.warnOnce(seenWarnings, "rule for "+rule.APIVersion+" "+rule.Kind, "listing its units failed: %v", err)
			continue
		}
		sort.Slice(units, func(i, j int) bool {
			if units[i].SpaceSlug != units[j].SpaceSlug {
				return units[i].SpaceSlug < units[j].SpaceSlug
			}
			return units[i].Slug < units[j].Slug
		})
		for _, unit := range units {
			resources, err := o.loadResources(ctx, unit, seenSources)
			if err != nil {
				if ctx.Err() != nil {
					return nil, "", ctx.Err()
				}
				o.warnOnce(seenWarnings, unit.SpaceSlug+"/"+unit.Slug, "%v", err)
				continue
			}
			for _, resource := range resources {
				if resource.APIVersion != rule.APIVersion || resource.Kind != rule.Kind {
					continue
				}
				targets = append(targets, observeTarget{
					APIVersion: resource.APIVersion, Kind: resource.Kind,
					Namespace: resource.Namespace, Name: resource.Name,
					Paths:     rule.Paths,
					Tolerance: rule.tolerance, MaxAge: rule.maxAge, MinInterval: minInterval,
					SpaceID: unit.SpaceID, UnitID: unit.UnitID,
					SpaceSlug: unit.SpaceSlug, UnitSlug: unit.Slug,
				})
			}
		}
	}

	if len(targets) > observeMaxResources {
		for _, skipped := range targets[observeMaxResources:] {
			o.warnOnce(seenWarnings, skipped.String(), "not observed: this k8sbot already observes %d resources, the most it will", observeMaxResources)
		}
		targets = targets[:observeMaxResources]
	}
	return finish(targets)
}

// loadResources reads the resources a Unit declares, from its head Revision.
func (o *observer) loadResources(ctx context.Context, unit goclientnew.Unit, seen map[uuid.UUID]bool) ([]observedResource, error) {
	seen[unit.UnitID] = true
	if cached, ok := o.sources[unit.UnitID]; ok && cached.dataHash == unit.DataHash && unit.DataHash != "" {
		return cached.resources, nil
	}
	data, err := o.hub.unitData(ctx, unit.SpaceID, unit.UnitID)
	if err != nil {
		return nil, fmt.Errorf("read the unit: %w", err)
	}
	resources, err := parseResources(data)
	if err != nil {
		return nil, fmt.Errorf("read the unit's resources: %w", err)
	}
	o.sources[unit.UnitID] = observeSource{dataHash: unit.DataHash, resources: resources}
	return resources, nil
}

// parseResources names the Kubernetes resources in a Unit's data, a stream of
// YAML documents. A document that is not a named resource is passed over.
func parseResources(data []byte) ([]observedResource, error) {
	decoder := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
	var resources []observedResource
	for {
		var document map[string]any
		if err := decoder.Decode(&document); err != nil {
			if errors.Is(err, io.EOF) {
				return resources, nil
			}
			return nil, err
		}
		object := unstructured.Unstructured{Object: document}
		if object.GetAPIVersion() == "" || object.GetKind() == "" || object.GetName() == "" {
			continue
		}
		resources = append(resources, observedResource{
			APIVersion: object.GetAPIVersion(), Kind: object.GetKind(),
			Namespace: object.GetNamespace(), Name: object.GetName(),
		})
	}
}

// reconcile starts a watch for each target that has none, stops the watches no
// target needs, and reads again every object whose paths changed.
func (o *observer) reconcile(ctx context.Context, targets []observeTarget) {
	wanted := make(map[string]observeTarget, len(targets))
	for _, target := range targets {
		wanted[target.key()] = target
	}

	o.mu.Lock()
	defer o.mu.Unlock()
	for key, watch := range o.watches {
		if _, ok := wanted[key]; !ok {
			watch.stop()
			delete(o.watches, key)
			log.Printf("[INFO] k8sbot: observe: stopped watching %s", o.targets[key])
		}
	}
	previous := o.targets
	o.targets = wanted
	for key, target := range wanted {
		if _, running := o.watches[key]; running {
			if !equalStrings(previous[key].Paths, target.Paths) {
				o.queue.Add(key)
			}
			continue
		}
		watch, err := o.startWatch(ctx, key, target)
		if err != nil {
			// Tried again at the next refresh: the type may not be installed yet.
			log.Printf("[WARN] k8sbot: observe: cannot watch %s: %v", target, err)
			continue
		}
		o.watches[key] = watch
		log.Printf("[INFO] k8sbot: observe: watching %s", target)
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// startWatch starts the watch of one object, by name. A namespaced resource
// declared without a namespace is watched in every namespace, since the
// GitOps controller decides which one it lands in.
func (o *observer) startWatch(ctx context.Context, key string, target observeTarget) (*observeWatch, error) {
	gvk := schema.FromAPIVersionAndKind(target.APIVersion, target.Kind)
	mapping, err := o.mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
	if err != nil {
		// A type installed since the mapper last asked.
		if resettable, ok := o.mapper.(meta.ResettableRESTMapper); ok {
			resettable.Reset()
		}
		return nil, fmt.Errorf("the cluster does not serve %s %s: %w", target.APIVersion, target.Kind, err)
	}
	// Whatever let a rule for Secrets get this far, none is ever watched: the
	// resource is judged by what the cluster maps the type to, not by the
	// rule's spelling.
	if mapping.Resource.Group == "" && mapping.Resource.Resource == "secrets" {
		return nil, errors.New("Secrets are never observed")
	}
	namespace := metav1.NamespaceAll
	if mapping.Scope.Name() == meta.RESTScopeNameNamespace {
		namespace = target.Namespace
	}

	informer := dynamicinformer.NewFilteredDynamicInformer(o.dyn, mapping.Resource, namespace, observeResync,
		cache.Indexers{}, func(options *metav1.ListOptions) {
			options.FieldSelector = fields.OneTermEqualSelector("metadata.name", target.Name).String()
		}).Informer()
	// The default handler logs every retry. Say once why nothing is copied,
	// which is most often RBAC k8sbot was not given for this type.
	var once sync.Once
	if err := informer.SetWatchErrorHandler(func(_ *cache.Reflector, err error) {
		once.Do(func() {
			log.Printf("[WARN] k8sbot: observe: watch of %s failed (k8sbot needs get, list and watch on %s): %v",
				target, mapping.Resource.GroupResource(), err)
		})
	}); err != nil {
		return nil, err
	}
	enqueue := func(any) { o.queue.AddAfter(key, o.settle) }
	if _, err := informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    enqueue,
		UpdateFunc: func(_, current any) { enqueue(current) },
		// DeleteFunc: the observed Unit keeps what was last seen.
	}); err != nil {
		return nil, err
	}

	watchCtx, stop := context.WithCancel(ctx)
	go informer.Run(watchCtx.Done())
	return &observeWatch{informer: informer, stop: stop}, nil
}

func (o *observer) stopAll() {
	o.mu.Lock()
	defer o.mu.Unlock()
	for key, watch := range o.watches {
		watch.stop()
		delete(o.watches, key)
	}
}

func (o *observer) runWorker(ctx context.Context) {
	for {
		key, shutdown := o.queue.Get()
		if shutdown {
			return
		}
		if err := o.report(ctx, key); err != nil && ctx.Err() == nil {
			log.Printf("[WARN] k8sbot: observe: %v; trying again in %s", err, observeRefresh)
			o.queue.AddAfter(key, observeRefresh)
		}
		o.queue.Done(key)
	}
}

// report writes one observed object to its Unit if its selected fields are not
// what was last written.
func (o *observer) report(ctx context.Context, key string) error {
	o.mu.Lock()
	target, wanted := o.targets[key]
	watch := o.watches[key]
	space := o.space
	o.mu.Unlock()
	if !wanted || watch == nil {
		return nil
	}
	if space != o.observedSpace {
		// The file names another Space: nothing written so far is there.
		o.observedSpace, o.observedSpaceID = space, uuid.Nil
		o.written = map[string]observedWrite{}
	}
	object := pickObserved(watch.informer.GetStore().List(), target)
	if object == nil {
		return nil
	}
	// The last of three refusals: a Secret that reached a watch is not written.
	if isSecretType(object.GetAPIVersion(), object.GetKind()) {
		return nil
	}

	data, err := encodeObserved(withObservedSchema(projectObserved(object.Object, target.Paths)))
	if err != nil {
		return fmt.Errorf("encode %s: %w", target, err)
	}
	signature := string(data)
	last := o.written[key]
	if last.signature == signature {
		return nil
	}
	var observed any
	if err := yaml.Unmarshal(data, &observed); err != nil {
		return fmt.Errorf("decode %s: %w", target, err)
	}
	if !last.at.IsZero() {
		if wait := target.MinInterval - time.Since(last.at); wait > 0 {
			o.queue.AddAfter(key, wait)
			return nil
		}
		// A change within the tolerance waits, for a larger one or for MaxAge,
		// whichever comes first; the delayed add makes sure the last of them is
		// written even if the object changes no more.
		if wait := target.MaxAge - time.Since(last.at); wait > 0 && withinTolerance(last.observed, observed, target.Tolerance) {
			o.queue.AddAfter(key, wait)
			return nil
		}
	}

	spaceID, err := o.resolveObservedSpace(ctx)
	if err != nil {
		return err
	}
	slug := last.slug
	unitID := last.unitID
	if unitID == uuid.Nil {
		// The first sight of this object since k8sbot started: the Unit may be
		// there already, holding what an earlier run wrote.
		slug = target.observedSlug(false)
		unit, err := o.hub.findUnit(ctx, spaceID, slug)
		if err != nil {
			return fmt.Errorf("find the observed unit %s/%s: %w", o.observedSpace, slug, err)
		}
		if unit != nil && !target.mirroredBy(unit) {
			// The slug is taken by another resource: a kind of the same name in
			// another API group. This one's Unit carries its group.
			slug = target.observedSlug(true)
			if unit, err = o.hub.findUnit(ctx, spaceID, slug); err != nil {
				return fmt.Errorf("find the observed unit %s/%s: %w", o.observedSpace, slug, err)
			}
			// That one taken too, by yet another resource, leaves no Unit to
			// write this one to: writing would put it over the other's.
			if unit != nil && !target.mirroredBy(unit) {
				return fmt.Errorf("%s is not written: the units %s and %s in %s both mirror other resources",
					target, target.observedSlug(false), slug, o.observedSpace)
			}
		}
		if unit == nil {
			unit, err = o.hub.createUnit(ctx, spaceID, observedUnit(target, slug))
			if err != nil {
				return fmt.Errorf("create the observed unit %s/%s: %w", o.observedSpace, slug, err)
			}
			log.Printf("[INFO] k8sbot: observe: created %s/%s for %s", o.observedSpace, slug, target)
		} else {
			existing, err := o.hub.unitData(ctx, spaceID, unit.UnitID)
			if err != nil {
				return fmt.Errorf("read the observed unit %s/%s: %w", o.observedSpace, slug, err)
			}
			if bytes.Equal(existing, data) {
				o.written[key] = observedWrite{unitID: unit.UnitID, slug: slug, signature: signature, observed: observed}
				return nil
			}
			// Within the tolerance of what an earlier run wrote, the change
			// waits as it would have had k8sbot not restarted, from now.
			var written any
			if yaml.Unmarshal(existing, &written) == nil && withinTolerance(written, observed, target.Tolerance) {
				o.written[key] = observedWrite{unitID: unit.UnitID, slug: slug, signature: string(existing), observed: written, at: time.Now()}
				o.queue.AddAfter(key, target.MaxAge)
				return nil
			}
		}
		unitID = unit.UnitID
	}

	description := fmt.Sprintf("k8sbot observed %s", target)
	if err := o.hub.writeUnitData(ctx, spaceID, unitID, data, description); err != nil {
		// The Unit may have been deleted: look it up again next time.
		o.written[key] = observedWrite{}
		return fmt.Errorf("write the observed unit %s/%s: %w", o.observedSpace, slug, err)
	}
	o.written[key] = observedWrite{unitID: unitID, slug: slug, signature: signature, observed: observed, at: time.Now()}
	log.Printf("[INFO] k8sbot: observe: wrote %s/%s from %s", o.observedSpace, slug, target)
	return nil
}

// pickObserved finds the target's object among those a watch holds. The watch
// is by name, so there is more than one only for a resource declared without a
// namespace and present in several. An object stamped as coming from another
// Unit is not the target's; one with no stamp is taken on its name.
func pickObserved(objects []any, target observeTarget) *unstructured.Unstructured {
	var unstamped *unstructured.Unstructured
	for _, item := range objects {
		object, ok := item.(*unstructured.Unstructured)
		if !ok || object.GetName() != target.Name {
			continue
		}
		if target.Namespace != "" && object.GetNamespace() != "" && object.GetNamespace() != target.Namespace {
			continue
		}
		stamp := object.GetAnnotations()[originAnnotation]
		if stamp == "" {
			if unstamped == nil {
				unstamped = object
			}
			continue
		}
		var from origin
		if err := json.Unmarshal([]byte(stamp), &from); err != nil || from.UnitID != target.UnitID.String() {
			continue
		}
		return object
	}
	return unstamped
}

func (o *observer) resolveObservedSpace(ctx context.Context) (uuid.UUID, error) {
	if o.observedSpaceID != uuid.Nil {
		return o.observedSpaceID, nil
	}
	id, found, err := o.hub.findSpace(ctx, o.observedSpace)
	if err != nil {
		return uuid.Nil, fmt.Errorf("resolve the observed space %q: %w", o.observedSpace, err)
	}
	if !found {
		return uuid.Nil, fmt.Errorf("the observed space %q does not exist, or k8sbot's identity cannot view it", o.observedSpace)
	}
	o.observedSpaceID = id
	return id, nil
}

// observedUnit is the Unit k8sbot creates for a target. Its labels find the
// observed Units of a Space, a Unit, a kind or a namespace without reading
// data, and its annotations name what it mirrors exactly.
func observedUnit(target observeTarget, slug string) goclientnew.Unit {
	labels := map[string]string{
		"ObservedBy":    "k8sbot",
		"ObservedSpace": target.SpaceSlug,
		"ObservedUnit":  target.UnitSlug,
		"ObservedKind":  target.Kind,
	}
	if target.Namespace != "" {
		labels["ObservedNamespace"] = target.Namespace
	}
	return goclientnew.Unit{
		Slug:          slug,
		ToolchainType: observedToolchain,
		Labels:        labels,
		Annotations: map[string]string{
			"confighub.com/observed-space-id": target.SpaceID.String(),
			"confighub.com/observed-unit-id":  target.UnitID.String(),
			observedResourceAnnotation:        target.observedResource(),
		},
		LastChangeDescription: "k8sbot created the observed unit for " + target.String(),
	}
}

// hubObserver is observeHub on the ConfigHub API, as k8sbot's identity.
type hubObserver struct {
	client    *cubapi.Client
	targetRef string
}

func (h hubObserver) targetID(ctx context.Context) (uuid.UUID, error) {
	target, err := resolveTarget(ctx, h.client, cubapi.ParseRef(h.targetRef))
	if err != nil {
		return uuid.Nil, err
	}
	return target.TargetID, nil
}

func (h hubObserver) ruleUnits(ctx context.Context, targetID uuid.UUID, rule observeRule) ([]goclientnew.Unit, error) {
	// TargetID is the Target a Unit is released to, so this is the Units k8sbot
	// can view by its grants on the Target, and no others it may happen to see.
	where := cubapi.NewWhere(fmt.Sprintf("TargetID = '%s'", targetID))
	// ConfigHub's filters are clauses joined by AND, with no parentheses and no
	// OR, so the rule's where is appended as it is.
	where = where.And(rule.Where)
	resourceType := rule.APIVersion + "/" + rule.Kind
	listed, err := cubapi.ListUnits(ctx, h.client, where, cubapi.ListOpts{Include: "SpaceID"},
		func(params *goclientnew.ListAllUnitsParams) {
			params.ResourceType = &resourceType
			if rule.WhereData != "" {
				params.WhereData = &rule.WhereData
			}
		})
	if err != nil {
		return nil, err
	}
	units := make([]goclientnew.Unit, 0, len(listed))
	for _, extended := range listed {
		if extended.Unit == nil {
			continue
		}
		unit := *extended.Unit
		if unit.SpaceSlug == "" && extended.Space != nil {
			unit.SpaceSlug = extended.Space.Slug
		}
		units = append(units, unit)
	}
	return units, nil
}

func (h hubObserver) findUnit(ctx context.Context, spaceID uuid.UUID, slug string) (*goclientnew.Unit, error) {
	where := cubapi.NewWhere("").Slug(slug).SpaceID(spaceID)
	listed, err := cubapi.ListUnits(ctx, h.client, where, cubapi.ListOpts{})
	if err != nil {
		return nil, err
	}
	for _, extended := range listed {
		if extended.Unit != nil && extended.Unit.Slug == slug && extended.Unit.SpaceID == spaceID {
			return extended.Unit, nil
		}
	}
	return nil, nil
}

func (h hubObserver) unitData(ctx context.Context, spaceID, unitID uuid.UUID) ([]byte, error) {
	data, err := cubapi.UnitData(ctx, h.client, spaceID, unitID)
	return []byte(data), err
}

func (h hubObserver) findSpace(ctx context.Context, slug string) (uuid.UUID, bool, error) {
	listed, err := cubapi.ListSpaces(ctx, h.client, cubapi.NewWhere("").Slug(slug), cubapi.ListOpts{})
	if err != nil {
		return uuid.Nil, false, err
	}
	for _, extended := range listed {
		if extended.Space != nil && extended.Space.Slug == slug {
			return extended.Space.SpaceID, true, nil
		}
	}
	return uuid.Nil, false, nil
}

func (h hubObserver) createUnit(ctx context.Context, spaceID uuid.UUID, unit goclientnew.Unit) (*goclientnew.Unit, error) {
	res, err := h.client.API.CreateUnitWithResponse(ctx, spaceID, &goclientnew.CreateUnitParams{}, unit)
	if cubapi.IsAPIError(err, res) {
		return nil, cubapi.InterpretErrorGeneric(err, res)
	}
	if res.JSON200 == nil || res.JSON200.Unit == nil {
		return nil, errors.New("the response carried no unit")
	}
	return res.JSON200.Unit, nil
}

func (h hubObserver) writeUnitData(ctx context.Context, spaceID, unitID uuid.UUID, data []byte, description string) error {
	params := &goclientnew.UploadUnitDataParams{}
	if description != "" {
		params.LastChangeDescription = &description
	}
	res, err := h.client.API.UploadUnitDataWithBodyWithResponse(ctx, spaceID, unitID, params,
		"application/octet-stream", bytes.NewReader(data))
	if cubapi.IsAPIError(err, res) {
		return cubapi.InterpretErrorGeneric(err, res)
	}
	return nil
}
