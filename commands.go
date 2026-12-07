// Copyright (C) ConfigHub, Inc.
// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"

	"github.com/confighub/sdk/core/channel"
	goclientnew "github.com/confighub/sdk/core/openapi/goclient-new"
)

// commandSync is the command k8sbot handles: sync now, on demand. It has one
// name whichever controller k8sbot drives, so a caller asks the same thing of
// every cluster.
const commandSync = "gitops.sync"

// Options of commandSync.
const (
	optionName  = "name"
	optionSpace = "space"
)

// commands is what k8sbot handles, as its Channel has to declare it for
// ConfigHub to deliver runs (`k8sbot --print-commands`). A Channel that does
// not declare it gets no runs, and k8sbot reacts to events as before.
func commands() map[string]goclientnew.CommandSignature {
	return map[string]goclientnew.CommandSignature{
		commandSync: {
			Description: "Sync now: ask the GitOps controller k8sbot drives (Argo CD, Flux or Sveltos) to sync an Application, OCIRepository or profile without waiting for its next reconciliation. " +
				"The run completes when the sync is requested; the outcome of the sync shows as the Release's live status.",
			Options: []goclientnew.CommandOption{
				{
					Name:        optionName,
					DataType:    "string",
					Description: "the Application, OCIRepository or profile to sync, as k8sbot names it: an Argo CD Application or Sveltos ClusterProfile by name, a Flux OCIRepository or Sveltos Profile as <namespace>/<name>",
					Example:     "my-app",
				},
				{
					Name:        optionSpace,
					DataType:    "string",
					Description: "a Space slug: sync everything that deploys from that Space, as k8sbot does when a Release is published there",
					Example:     "my-app-prod",
				},
			},
		},
	}
}

// syncResult is the result of a commandSync run.
type syncResult struct {
	// Controller is the GitOps controller the sync was requested of.
	Controller string
	// Synced names what a sync was requested for, in the order requested.
	Synced []string
}

// makeSyncHandler returns the handler for commandSync. A run names what to
// sync with one of its options: name, a single object, or space, everything
// that deploys from a Space, resolved as a release.published event's Space is.
// With neither, the run syncs ARGO_APP when that is set. The run completes
// once every sync is requested, and fails naming the ones that could not be.
func makeSyncHandler(syncer Syncer, cfg config) channel.Handler {
	return func(ctx context.Context, run *channel.Run) (json.RawMessage, error) {
		result, err := syncOnDemand(ctx, syncer, cfg, run.String(optionName), run.String(optionSpace))
		if err != nil {
			log.Printf("[WARN] k8sbot: %s (run=%s): %v", commandSync, run.CommandRunID, err)
			return nil, err
		}
		log.Printf("[INFO] k8sbot: %s (run=%s) → sync of %s triggered", commandSync, run.CommandRunID, strings.Join(result.Synced, ", "))
		return json.Marshal(result)
	}
}

// syncOnDemand is one commandSync run: it works out what name and space ask
// for and requests a sync of each. An error that is a channel.Rejection means
// the options were not ones it accepts and nothing was tried.
func syncOnDemand(ctx context.Context, syncer Syncer, cfg config, name, space string) (*syncResult, error) {
	name, space = strings.TrimSpace(name), strings.TrimSpace(space)

	var appNames []string
	switch {
	case name != "" && space != "":
		return nil, channel.Reject("give %s or %s, not both", optionName, optionSpace)
	case name != "":
		appNames = []string{name}
	case space != "" || cfg.ArgoApp != "":
		appNames = appNamesForSlug(ctx, syncer, cfg, space)
		if len(appNames) == 0 {
			return nil, fmt.Errorf("no %s sync target found for space %q", cfg.Controller, space)
		}
	default:
		return nil, channel.Reject("give %s or %s", optionName, optionSpace)
	}

	result := &syncResult{Controller: cfg.Controller, Synced: []string{}}
	var failures []string
	for _, appName := range appNames {
		err := syncer.Sync(ctx, appName)
		countSync(ctx, err)
		if err != nil {
			failures = append(failures, fmt.Sprintf("%s: %v", appName, err))
			continue
		}
		result.Synced = append(result.Synced, appName)
	}
	if len(failures) > 0 {
		message := "sync failed for " + strings.Join(failures, "; ")
		if len(result.Synced) > 0 {
			message += "; synced " + strings.Join(result.Synced, ", ")
		}
		return nil, errors.New(message)
	}
	return result, nil
}
