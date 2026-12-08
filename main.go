// Copyright (C) ConfigHub, Inc.
// SPDX-License-Identifier: MIT

// Command k8sbot is a ConfigHub bot that force-syncs Argo CD applications.
//
// It listens on a ConfigHub Channel: it claims the Channel as the service
// account whose key it holds and polls it, force-syncing the corresponding Argo CD Application
// whenever ConfigHub delivers a release the Channel subscribes to.
// This makes a deploy feel immediate instead of waiting for Argo's next
// reconciliation.
//
// Its reaction (force-sync) is its own; the event only says the desired state
// for a (space, target) changed.
//
// k8sbot also handles one command, gitops.sync: the same sync, on demand, for
// a named Application or for a Space. A Channel that declares the command
// delivers its runs; one that does not delivers events only.
//
// With --print-subscriptions it prints the Subscriptions its Channel should
// have, for `cub channel create ... --subscriptions -`, and with
// --print-commands the commands, for `--commands -`.
//
// `k8sbot docgen env` prints k8sbot's environment variables as a JSON Schema.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"

	"github.com/confighub/sdk/core/channel"
	"github.com/confighub/sdk/core/cubapi"
	goclientnew "github.com/confighub/sdk/core/openapi/goclient-new"
	"golang.org/x/sync/errgroup"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "docgen" {
		if err := runDocgen(os.Args[2:], os.Stdout); err != nil {
			log.Fatalf("[FATAL] %v", err)
		}
		return
	}

	printSubscriptions := flag.Bool("print-subscriptions", false, "print the Channel subscriptions k8sbot expects and exit")
	printCommands := flag.Bool("print-commands", false, "print the commands k8sbot handles, as JSON for cub channel create or update --commands, and exit")
	flag.Parse()
	if *printSubscriptions {
		encoded, _ := json.MarshalIndent(subscriptions(), "", "  ")
		fmt.Println(string(encoded))
		return
	}
	if *printCommands {
		encoded, _ := json.MarshalIndent(commands(), "", "  ")
		fmt.Println(string(encoded))
		return
	}

	cfg, err := loadConfig()
	if err != nil {
		log.Fatalf("[FATAL] %v", err)
	}

	syncer, err := newSyncer(cfg)
	if err != nil {
		log.Fatalf("[FATAL] %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	hub, err := newHubClient(ctx, cfg)
	if err != nil {
		log.Fatalf("[FATAL] %v", err)
	}

	// Set up the counters before anything that counts starts. Disabled, they
	// stay no-ops and no port is opened.
	var metricsHandler http.Handler
	if cfg.MetricsEnabled {
		metricsHandler = setupMetrics(cfg.Controller)
	} else {
		log.Printf("[INFO] metrics disabled (METRICS_ENABLED=false)")
	}

	// Concurrency one: a gitops.sync run is a patch or two, and events are
	// handled in delivery order on the poll goroutine regardless. The handler
	// is registered whether or not the Channel declares the command; undeclared,
	// the listener says so at start and no run arrives.
	//
	// The observer, when there is one, is told of every event after it is
	// handled: a published Release may have changed which resources exist.
	var observe *observer
	if cfg.ObservedSpace != "" {
		// Like live-status reporting, it needs Kubernetes access and is skipped
		// with a warning without it.
		if observe, err = newObserver(cfg, hub); err != nil {
			log.Printf("[WARN] observing disabled: %v", err)
			observe = nil
		}
	}
	handleEvent := makeEventHandler(syncer, cfg)
	listener := channel.NewListener(hub, cubapi.ParseRef(cfg.Channel), channel.Options{Concurrency: 1}).
		Handle(commandSync, makeSyncHandler(syncer, cfg)).
		OnEvent(func(ctx context.Context, event *goclientnew.EventLog) {
			handleEvent(ctx, event)
			if observe != nil {
				observe.Kick()
			}
		})

	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		log.Printf("[INFO] k8sbot starting; listening on channel %s at %s", cfg.Channel, cfg.ConfigHubURL)
		return listener.Run(gctx)
	})

	// Sync and live-status report counts (OpenTelemetry, exported for
	// Prometheus). Best-effort: a port that cannot be opened warns rather than
	// stopping the bot.
	g.Go(func() error { return serveMetrics(gctx, cfg.MetricsAddr, metricsHandler) })

	// Once, at startup, store facts about the cluster on its Target. Like
	// live-status reporting, it is best-effort: without cluster access or Edit
	// on the Target, k8sbot warns and goes on syncing.
	if cfg.Target != "" {
		g.Go(func() error {
			if err := collectTargetFacts(gctx, cfg, hub); err != nil && gctx.Err() == nil {
				log.Printf("[WARN] cluster facts not collected: %v", err)
			}
			return nil
		})
	}

	// Alongside the channel, optionally watch Argo CD Applications and report
	// their live status back to ConfigHub. It needs Kubernetes access; if the
	// client cannot be built (e.g. run out of cluster with no kubeconfig), skip
	// it with a warning rather than failing the bot.
	if cfg.ReportLiveStatus {
		if rep, err := newReporter(cfg, hub); err != nil {
			log.Printf("[WARN] live-status reporting disabled: %v", err)
		} else {
			log.Printf("[INFO] k8sbot: live-status reporting enabled")
			g.Go(func() error { return rep.Run(gctx) })
		}
	}

	// Copy the fields Units ask to have observed into the observed Space.
	if observe != nil {
		log.Printf("[INFO] k8sbot: observing enabled, writing to space %s", cfg.ObservedSpace)
		g.Go(func() error { return observe.Run(gctx) })
	}

	if err := g.Wait(); err != nil && ctx.Err() == nil {
		log.Fatalf("[FATAL] %v", err)
	}
	log.Printf("[INFO] k8sbot shutting down")
}

// newHubClient builds the one ConfigHub client k8sbot uses, as the service
// account whose key it holds. Each session is bought with a short-lived
// assertion signed by that key, so nothing replayable crosses the wire. The
// client authenticates once here, so a bad key fails the start, and renews its
// session on a 401 for as long as the process runs.
func newHubClient(ctx context.Context, cfg config) (*cubapi.Client, error) {
	signer, err := cubapi.NewAssertionSigner([]byte(cfg.PrivateKey), "", "")
	if err != nil {
		return nil, fmt.Errorf("CONFIGHUB_AUTH_PRIVATE_KEY: %w", err)
	}
	authenticate := cubapi.AssertionAuthenticator(cfg.ConfigHubURL, signer)
	session, err := authenticate(ctx)
	if err != nil {
		return nil, fmt.Errorf("authenticating to %s with key %s: %w", cfg.ConfigHubURL, signer.Kid(), err)
	}
	return cubapi.NewClient(cubapi.ClientOptions{
		ServerURL:     cfg.ConfigHubURL,
		Session:       session,
		Authenticator: authenticate,
		UserAgent:     "k8sbot",
	})
}
