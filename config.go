// Copyright (C) ConfigHub, Inc.
// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"strings"

	"github.com/sethvargo/go-envconfig"
)

// config holds k8sbot's runtime configuration, all sourced from the environment.
//
// The ConfigHub key identifies k8sbot to ConfigHub; the Channel is the mailbox
// it listens on. Its authority against the GitOps controller is the Kubernetes
// ServiceAccount it runs as (or a local kubeconfig), never brokered through
// ConfigHub.
//
// k8sbot reacts to the ConfigHub events its Channel subscribes to: release
// facts, scoped on the Channel to whatever Spaces or Targets the
// operator chose. It force-syncs the corresponding Argo CD Application, Sveltos
// profile or Flux OCIRepository, which comes from ArgoApp when set (Argo CD
// only), otherwise from the event itself (its Space slug names every
// Application, profile or repository whose OCI source is that Space, and the
// one named after it).
type config struct {
	ConfigHubURL string

	// PrivateKey is the service account key k8sbot authenticates with, as a
	// private JWK. It signs a short-lived assertion per session, so ConfigHub
	// holds only the public half.
	PrivateKey string

	// Channel names the ConfigHub Channel k8sbot claims and polls, as
	// <space>/<slug> or a UUID. What it delivers — which event types, for which
	// Spaces and Targets — is the Channel's Subscriptions, set with cub, not here.
	Channel string

	// Target names the ConfigHub Target that represents the cluster k8sbot
	// runs in, as <space>/<slug> or a UUID. When it is set, k8sbot collects
	// facts about the cluster at startup and stores them on the Target; when it
	// is not, it collects none.
	Target string

	// Controller selects the GitOps controller k8sbot drives: "argocd"
	// (default), "sveltos" or "flux". The Argo* settings below apply to Argo CD
	// only.
	Controller string

	// FluxNamespace is where an OCIRepository named without a namespace is looked
	// up (defaults to "flux-system"). Flux only.
	FluxNamespace string

	// ArgoNamespace is where the Application resources live (defaults to
	// "argocd"). ArgoRefreshType is "hard" or "normal".
	ArgoNamespace   string
	ArgoRefreshType string

	// ArgoApp, when set, is the single Application every matching event
	// force-syncs (the simplest deployment).
	ArgoApp string

	// ReportLiveStatus enables the reporter that watches Argo CD Applications and
	// writes their status back to the Release each one is running. On by default;
	// set CONFIGHUB_REPORT_LIVE_STATUS=false to disable. It needs Kubernetes
	// access (in-cluster or a kubeconfig); when it cannot reach the cluster it is
	// skipped with a warning rather than failing the bot.
	ReportLiveStatus bool

	// ObserveFile is the path of the observe file: which fields of which
	// resource types k8sbot copies into ConfigHub Units, and the Space it
	// writes them to. Empty, k8sbot observes nothing.
	ObserveFile string

	// MetricsEnabled turns the Prometheus metrics server on (the default). Set
	// METRICS_ENABLED=false and k8sbot opens no metrics port and its counters
	// stay no-ops.
	MetricsEnabled bool

	// MetricsAddr is the address k8sbot serves its Prometheus metrics on, at
	// /metrics (defaults to ":9090").
	MetricsAddr string
}

// retiredEnv names the variables an earlier k8sbot read, for its subscriptions, its
// assertion audience or the Argo CD REST API, each with why it no longer does. One that is still set is ignored with a warning
// rather than silently: a deployment that sets it expects it to do something.
var retiredEnv = []struct{ name, reason string }{
	{"CONFIGHUB_ASSERTION_AUDIENCE", "k8sbot signs its assertions for ConfigHub's token endpoint"},
	{"CONFIGHUB_SUBSCRIPTION_NAME", "the events k8sbot receives are the Subscriptions of its channel"},
	{"CONFIGHUB_EVENT_SPACE_ID", "the events k8sbot receives are the Subscriptions of its channel"},
	{"CONFIGHUB_EVENT_TARGET_ID", "the events k8sbot receives are the Subscriptions of its channel"},
	{"ARGO_SYNC_MODE", "k8sbot syncs Argo CD Applications through the Kubernetes API only"},
	{"ARGOCD_SERVER", "k8sbot syncs Argo CD Applications through the Kubernetes API only"},
	{"ARGOCD_AUTH_TOKEN", "k8sbot syncs Argo CD Applications through the Kubernetes API only"},
	{"ARGOCD_INSECURE", "k8sbot syncs Argo CD Applications through the Kubernetes API only"},
	{"ARGO_APP_NAMESPACE", "k8sbot syncs Argo CD Applications through the Kubernetes API only; set ARGO_NAMESPACE"},
	{"ARGO_PRUNE", "k8sbot syncs Argo CD Applications through the Kubernetes API only; set prune in the Application's syncPolicy"},
	{"ARGO_FORCE", "k8sbot syncs Argo CD Applications through the Kubernetes API only"},
}

// envVars is k8sbot's environment: go-envconfig reads it, and `k8sbot docgen
// env` describes it as a JSON Schema, whose property names are the json tags and
// whose descriptions, defaults and allowed values are the description, default
// and enum tags. Every variable is a string, as an environment variable is. An
// empty one is the same as an unset one, so loadConfig applies the defaults
// rather than go-envconfig, which would keep an empty value.
type envVars struct {
	ConfigHubURL     string `env:"CONFIGHUB_URL" json:"CONFIGHUB_URL" description:"Base URL of the ConfigHub API, as k8sbot reaches it. Required."`
	PrivateKey       string `env:"CONFIGHUB_AUTH_PRIVATE_KEY" json:"CONFIGHUB_AUTH_PRIVATE_KEY" description:"Private JWK of the ConfigHub service account k8sbot authenticates as, as cub serviceaccount key add --generate writes it. Required; supply it from a Secret."`
	Channel          string `env:"CONFIGHUB_CHANNEL" json:"CONFIGHUB_CHANNEL" description:"ConfigHub Channel k8sbot claims and polls, as space/slug or a UUID. Its Subscriptions, set with cub, decide which events k8sbot receives. Required."`
	Target           string `env:"CONFIGHUB_TARGET" json:"CONFIGHUB_TARGET" description:"ConfigHub Target that represents the cluster, as space/slug or a UUID. When set, k8sbot stores facts about the cluster on it at startup, which needs Edit on the Target."`
	Controller       string `env:"GITOPS_CONTROLLER" json:"GITOPS_CONTROLLER" default:"argocd" enum:"argocd,sveltos,flux" description:"GitOps controller k8sbot drives."`
	FluxNamespace    string `env:"FLUX_NAMESPACE" json:"FLUX_NAMESPACE" default:"flux-system" description:"Flux only: where k8sbot looks for the OCIRepository named after a Space when listing OCIRepositories fails."`
	ArgoNamespace    string `env:"ARGO_NAMESPACE" json:"ARGO_NAMESPACE" default:"argocd" description:"Argo CD only: namespace holding the Applications."`
	ArgoRefreshType  string `env:"ARGO_REFRESH_TYPE" json:"ARGO_REFRESH_TYPE" default:"hard" enum:"hard,normal" description:"Argo CD only: refresh to request. hard re-resolves the source, including an OCI tag's digest."`
	ArgoApp          string `env:"ARGO_APP" json:"ARGO_APP" description:"Argo CD only: the one Application every event syncs. Unset, the event's Space names the Applications to sync."`
	ReportLiveStatus string `env:"CONFIGHUB_REPORT_LIVE_STATUS" json:"CONFIGHUB_REPORT_LIVE_STATUS" default:"true" enum:"true,false" description:"Whether k8sbot writes the status of what the controller deployed to each Release's LiveStatus."`
	ObserveFile      string `env:"OBSERVE_CONFIG_FILE" json:"OBSERVE_CONFIG_FILE" description:"Path of the observe file, a YAML document naming resource types, the fields to copy from each, such as status, and the ConfigHub Space to write them to. When set, with CONFIGHUB_TARGET, k8sbot watches the resources of those types that the Units released to the Target declare, and copies the fields into one Unit per resource. The file is read again every minute. Unset, k8sbot observes nothing."`
	MetricsEnabled   string `env:"METRICS_ENABLED" json:"METRICS_ENABLED" default:"true" enum:"true,false" description:"Whether k8sbot serves Prometheus metrics. false opens no metrics port."`
	MetricsAddr      string `env:"METRICS_ADDR" json:"METRICS_ADDR" default:":9090" description:"Address k8sbot serves Prometheus metrics on, at /metrics: sync, unresolved event and live-status report counts."`
}

func loadConfig() (config, error) {
	var env envVars
	if err := envconfig.Process(context.Background(), &env); err != nil {
		return config{}, fmt.Errorf("read the environment: %w", err)
	}
	cfg := config{
		ConfigHubURL:     env.ConfigHubURL,
		PrivateKey:       env.PrivateKey,
		Channel:          env.Channel,
		Target:           env.Target,
		Controller:       env.Controller,
		FluxNamespace:    env.FluxNamespace,
		ArgoNamespace:    env.ArgoNamespace,
		ArgoRefreshType:  env.ArgoRefreshType,
		ArgoApp:          env.ArgoApp,
		ReportLiveStatus: env.ReportLiveStatus != "false",
		ObserveFile:      strings.TrimSpace(env.ObserveFile),
		MetricsEnabled:   env.MetricsEnabled != "false",
		MetricsAddr:      env.MetricsAddr,
	}
	if cfg.Controller == "" {
		cfg.Controller = ControllerArgoCD
	}
	if cfg.ArgoNamespace == "" {
		cfg.ArgoNamespace = "argocd"
	}
	if cfg.ArgoRefreshType == "" {
		cfg.ArgoRefreshType = "hard"
	}
	if cfg.MetricsAddr == "" {
		cfg.MetricsAddr = ":9090"
	}

	required := map[string]string{
		"CONFIGHUB_URL":              cfg.ConfigHubURL,
		"CONFIGHUB_AUTH_PRIVATE_KEY": cfg.PrivateKey,
		"CONFIGHUB_CHANNEL":          cfg.Channel,
	}
	switch cfg.Controller {
	case ControllerArgoCD:
		// No extra required vars: in-cluster credentials come from the
		// ServiceAccount, and ARGO_NAMESPACE has a default.
	case ControllerSveltos, ControllerFlux:
		// No extra required vars: in-cluster credentials come from the
		// ServiceAccount. The ARGO_* settings are Argo-only; clear them so none of
		// them, ARGO_APP above all, changes what a Sveltos or Flux deployment
		// syncs.
		cfg.ArgoApp, cfg.ArgoNamespace, cfg.ArgoRefreshType = "", "", ""
	default:
		return config{}, fmt.Errorf("invalid GITOPS_CONTROLLER %q: must be %q, %q or %q",
			cfg.Controller, ControllerArgoCD, ControllerSveltos, ControllerFlux)
	}
	if cfg.Controller == ControllerFlux {
		if cfg.FluxNamespace == "" {
			cfg.FluxNamespace = "flux-system"
		}
	} else {
		cfg.FluxNamespace = ""
	}

	// The observe file says which types; the Units released to the Target say
	// which resources.
	if cfg.ObserveFile != "" && cfg.Target == "" {
		return config{}, fmt.Errorf("OBSERVE_CONFIG_FILE is set and CONFIGHUB_TARGET is not: k8sbot observes resources of the units released to its target")
	}

	var missing []string
	for name, value := range required {
		if value == "" {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		return config{}, fmt.Errorf("missing required environment variables: %s", strings.Join(missing, ", "))
	}

	for _, retired := range retiredEnv {
		if os.Getenv(retired.name) != "" {
			log.Printf("[WARN] %s is ignored: %s", retired.name, retired.reason)
		}
	}
	return cfg, nil
}
