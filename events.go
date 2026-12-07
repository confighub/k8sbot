// Copyright (C) ConfigHub, Inc.
// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"log"
	"slices"
	"sort"
	"strconv"
	"strings"

	goclientnew "github.com/confighub/sdk/core/openapi/goclient-new"
)

// Event types k8sbot reacts to. ConfigHub's event vocabulary is open-ended and
// owned by the server, so — like the API spec and the SDK — k8sbot names the
// ones it cares about itself rather than relying on shared constants.
const eventTypeReleasePublished = "release.published"

// subscriptions is what k8sbot's Channel should subscribe to: the release
// facts, for every Space and Target. It is the default an operator
// creates the Channel with (`k8sbot --print-subscriptions`), and narrows on
// the Channel by adding a SpaceID or TargetID, or more entries, with cub.
func subscriptions() []goclientnew.EventSubscription {
	return []goclientnew.EventSubscription{
		{EventTypes: []string{eventTypeReleasePublished}},
	}
}

// makeEventHandler returns the callback the Channel listener invokes for each
// delivered event. k8sbot reacts by syncing the corresponding Argo CD
// Applications — a reaction, not a command it was told to run. An event of a
// type k8sbot does not react to, which a Channel subscribed more widely than
// subscriptions() would deliver, is logged and skipped, as is a fact it cannot
// map to an Application.
func makeEventHandler(syncer Syncer, cfg config) func(context.Context, *goclientnew.EventLog) {
	return func(ctx context.Context, event *goclientnew.EventLog) {
		where := eventWhere(event)
		switch event.EventType {
		case eventTypeReleasePublished:
		default:
			log.Printf("[WARN] k8sbot: %s (%s) — not an event k8sbot reacts to; skipping. Narrow the channel's subscriptions.",
				event.EventType, where)
			return
		}

		appNames := resolveAppNames(ctx, syncer, cfg, event)
		if len(appNames) == 0 {
			countUnresolved(ctx)
			if slug := eventSpaceSlug(event); slug != "" {
				log.Printf("[WARN] k8sbot: %s (%s) — no %s sync target found for space %q; skipping.",
					event.EventType, where, cfg.Controller, slug)
				return
			}
			log.Printf("[WARN] k8sbot: %s (%s) — no sync target resolved; skipping.", event.EventType, where)
			return
		}

		for _, appName := range appNames {
			log.Printf("[INFO] k8sbot: %s (%s) → syncing %s %q", event.EventType, where, cfg.Controller, appName)

			err := syncer.Sync(ctx, appName)
			countSync(ctx, err)
			if err != nil {
				log.Printf("[ERROR] k8sbot: sync of %q failed: %v", appName, err)
				continue
			}
			log.Printf("[INFO] k8sbot: sync of %q triggered", appName)
		}
	}
}

// eventWhere describes an event's position and scope for the log.
func eventWhere(event *goclientnew.EventLog) string {
	id := func(u *goclientnew.UUID) string {
		if u == nil {
			return ""
		}
		return u.String()
	}
	return "space=" + id(event.SpaceID) + " target=" + id(event.TargetID) + " cursor=" + strconv.FormatInt(event.CursorID, 10)
}

// resolveAppNames maps a delivered event to the Argo CD Applications to sync.
// ArgoApp, when set, is the single Application every event targets. Otherwise the
// event payload's SpaceSlug — the slug of the Space the fact is about — is matched
// to every Application whose OCI source names that Space (.../space/<slug>), plus
// the Application named after the slug, by the app-name == space-slug convention.
// The source match finds Applications that kept the name Argo CD gave them when
// they were moved onto ConfigHub. Each Application appears once, in name order.
// release.published carries SpaceSlug. (The payload's
// BundleBaseName is the Release bundle's filename, which defaults to the Space ID,
// so it must not be used as the app name.) An event that resolves to nothing is
// left unhandled.
func resolveAppNames(ctx context.Context, syncer Syncer, cfg config, event *goclientnew.EventLog) []string {
	return appNamesForSlug(ctx, syncer, cfg, eventSpaceSlug(event))
}

// appNamesForSlug is resolveAppNames for a Space slug, wherever it came from:
// an event's payload or a gitops.sync run's space option.
func appNamesForSlug(ctx context.Context, syncer Syncer, cfg config, slug string) []string {
	if cfg.ArgoApp != "" {
		return []string{cfg.ArgoApp}
	}
	if slug == "" {
		return nil
	}
	apps, err := syncer.RepoURLs(ctx)
	if err != nil {
		// Without the list, fall back to the convention rather than drop the event.
		log.Printf("[WARN] k8sbot: listing %s sync targets for space %q failed: %v; trying the one named %q",
			cfg.Controller, slug, err, slug)
		return []string{slug}
	}
	return appNamesForSpace(apps, slug)
}

// appNamesForSpace returns, in name order, the Applications in apps (name ->
// source repoURLs) that are named slug or whose source repoURL names the Space slug.
// A namespaced key (<namespace>/<name>, as Sveltos Profiles and Flux
// OCIRepositories have) is named slug when its name part is.
func appNamesForSpace(apps map[string][]string, slug string) []string {
	var names []string
	for name, repoURLs := range apps {
		_, short, namespaced := strings.Cut(name, "/")
		if !namespaced {
			short = name
		}
		if short == slug || slices.ContainsFunc(repoURLs, func(u string) bool { return spaceSlugFromRepoURL(u) == slug }) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

// eventSpaceSlug returns the SpaceSlug carried by the event payload, or "" when
// the payload is absent or is not an object with one. The generated client
// decodes the payload as a generic JSON value, so it is read as a map.
func eventSpaceSlug(event *goclientnew.EventLog) string {
	payload, ok := event.Payload.(map[string]any)
	if !ok {
		return ""
	}
	slug, _ := payload["SpaceSlug"].(string)
	return slug
}
