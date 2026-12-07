// Copyright (C) ConfigHub, Inc.
// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/confighub/sdk/core/channel"
)

func TestCommands(t *testing.T) {
	signature, ok := commands()[commandSync]
	if !ok || len(commands()) != 1 {
		t.Fatalf("commands() = %v, want only %s", commands(), commandSync)
	}
	var options []string
	for _, option := range signature.Options {
		if option.Required {
			t.Errorf("option %s is required; a run gives either one", option.Name)
		}
		options = append(options, option.Name)
	}
	if want := []string{optionName, optionSpace}; !slices.Equal(options, want) {
		t.Fatalf("options = %v, want %v", options, want)
	}
}

// failingSyncer fails the sync of the names in fail.
type failingSyncer struct {
	fakeSyncer
	fail map[string]bool
}

func (f *failingSyncer) Sync(ctx context.Context, appName string) error {
	_ = f.fakeSyncer.Sync(ctx, appName)
	if f.fail[appName] {
		return errors.New("not found")
	}
	return nil
}

func TestSyncOnDemand(t *testing.T) {
	apps := map[string][]string{
		"orders":         nil,
		"dev-1-apptique": {"oci://gw/space/argo-apptique-dev-1"},
		"apptique-extra": {"oci://gw/space/argo-apptique-dev-1"},
	}
	cases := []struct {
		name        string
		cfg         config
		option      string
		space       string
		fail        []string
		wantSynced  []string // what the result names
		wantTried   []string // what Sync was called with; wantSynced when nil
		wantReject  bool
		wantFailure string
	}{
		{name: "a named object is synced as given", option: "anything", wantSynced: []string{"anything"}},
		{name: "a name is trimmed", option: " orders ", wantSynced: []string{"orders"}},
		{name: "a space resolves as an event's does", space: "argo-apptique-dev-1", wantSynced: []string{"apptique-extra", "dev-1-apptique"}},
		{name: "a space with nothing deploying from it fails", space: "nothing", wantTried: []string{}, wantFailure: `no argocd sync target found for space "nothing"`},
		{name: "both options are rejected", option: "orders", space: "orders", wantTried: []string{}, wantReject: true},
		{name: "neither option is rejected", wantTried: []string{}, wantReject: true},
		{name: "neither option syncs ARGO_APP when set", cfg: config{ArgoApp: "the-app"}, wantSynced: []string{"the-app"}},
		{name: "a space syncs ARGO_APP when set", cfg: config{ArgoApp: "the-app"}, space: "orders", wantSynced: []string{"the-app"}},
		{name: "a name wins over ARGO_APP", cfg: config{ArgoApp: "the-app"}, option: "orders", wantSynced: []string{"orders"}},
		{name: "a failed sync fails the run", option: "gone", fail: []string{"gone"}, wantTried: []string{"gone"}, wantFailure: "sync failed for gone: not found"},
		{
			name: "one failure of several names both", space: "argo-apptique-dev-1", fail: []string{"dev-1-apptique"},
			wantTried:   []string{"apptique-extra", "dev-1-apptique"},
			wantFailure: "sync failed for dev-1-apptique: not found; synced apptique-extra",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.cfg.Controller == "" {
				tc.cfg.Controller = ControllerArgoCD
			}
			syncer := &failingSyncer{fakeSyncer: fakeSyncer{apps: apps}, fail: map[string]bool{}}
			for _, name := range tc.fail {
				syncer.fail[name] = true
			}
			result, err := syncOnDemand(context.Background(), syncer, tc.cfg, tc.option, tc.space)

			wantTried := tc.wantTried
			if wantTried == nil {
				wantTried = tc.wantSynced
			}
			if !slices.Equal(syncer.synced, wantTried) && (len(syncer.synced) > 0 || len(wantTried) > 0) {
				t.Errorf("Sync called with %v, want %v", syncer.synced, wantTried)
			}

			var rejection *channel.Rejection
			switch {
			case tc.wantReject:
				if !errors.As(err, &rejection) {
					t.Fatalf("err = %v, want a rejection", err)
				}
			case tc.wantFailure != "":
				if err == nil || errors.As(err, &rejection) || !strings.Contains(err.Error(), tc.wantFailure) {
					t.Fatalf("err = %v, want a failure containing %q", err, tc.wantFailure)
				}
			default:
				if err != nil {
					t.Fatalf("err = %v", err)
				}
				if result.Controller != ControllerArgoCD || !slices.Equal(result.Synced, tc.wantSynced) {
					t.Fatalf("result = %+v, want %v synced", result, tc.wantSynced)
				}
			}
		})
	}
}
