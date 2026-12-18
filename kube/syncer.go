// Copyright (C) ConfigHub, Inc.
// SPDX-License-Identifier: MIT

// Package kube triggers an Argo CD sync through the Kubernetes API rather than
// the Argo CD REST API. It patches the Argo CD Application custom resource with
// the argocd.argoproj.io/refresh annotation, which tells Argo CD to re-compare
// against its source (and, for an OCI source, re-resolve tag->digest). Unlike
// the REST /sync call, a refresh only deploys when the Application has auto-sync
// enabled — an intentional gate.
package kube

import (
	"context"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	// Registers the auth-provider plugins a kubeconfig can name, such as oidc, as kubectl does.
	_ "k8s.io/client-go/plugin/pkg/client/auth"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// ApplicationsGVR is the GroupVersionResource of Argo CD Application custom
// resources.
var ApplicationsGVR = schema.GroupVersionResource{
	Group:    "argoproj.io",
	Version:  "v1alpha1",
	Resource: "applications",
}

// Config configures a Syncer. Namespace is where the Application resources live
// (Argo CD's namespace, or the app's own namespace in apps-in-any-namespace
// mode). RefreshType is "hard" or "normal"; empty means "hard".
type Config struct {
	Namespace   string
	RefreshType string
}

// Syncer triggers Argo CD syncs by annotating Application resources.
type Syncer struct {
	client      dynamic.Interface
	namespace   string
	refreshType string
}

// NewSyncer builds a Syncer. It uses the in-cluster ServiceAccount when running
// in a pod, falling back to the local kubeconfig (KUBECONFIG or ~/.kube/config)
// for out-of-cluster use.
func NewSyncer(cfg Config) (*Syncer, error) {
	client, err := NewDynamicClient()
	if err != nil {
		return nil, err
	}
	refreshType := cfg.RefreshType
	if refreshType == "" {
		refreshType = "hard"
	}
	return &Syncer{
		client:      client,
		namespace:   cfg.Namespace,
		refreshType: refreshType,
	}, nil
}

// NewDynamicClient builds a dynamic Kubernetes client, preferring the in-cluster
// ServiceAccount and falling back to the local kubeconfig. It is shared by the
// Syncer and the live-status reporter.
func NewDynamicClient() (dynamic.Interface, error) {
	restCfg, err := RestConfig()
	if err != nil {
		return nil, err
	}
	client, err := dynamic.NewForConfig(restCfg)
	if err != nil {
		return nil, fmt.Errorf("build kubernetes client: %w", err)
	}
	return client, nil
}

// RestConfig prefers in-cluster credentials and falls back to a kubeconfig
// file. It is shared by everything in k8sbot that talks to the cluster.
func RestConfig() (*rest.Config, error) {
	if cfg, err := rest.InClusterConfig(); err == nil {
		return cfg, nil
	}
	loadingRules := clientcmd.NewDefaultClientConfigLoadingRules()
	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		loadingRules, &clientcmd.ConfigOverrides{}).ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("build kubernetes config: %w", err)
	}
	return cfg, nil
}

// Sync requests an Argo CD refresh of the named Application by patching its
// argocd.argoproj.io/refresh annotation. Argo CD removes the annotation once it
// has processed the refresh, so re-patching re-triggers on the next event.
func (s *Syncer) Sync(ctx context.Context, appName string) error {
	patch := fmt.Appendf(nil,
		`{"metadata":{"annotations":{"argocd.argoproj.io/refresh":%q}}}`, s.refreshType)

	_, err := s.client.Resource(ApplicationsGVR).Namespace(s.namespace).
		Patch(ctx, appName, types.MergePatchType, patch, metav1.PatchOptions{})
	if err != nil {
		return fmt.Errorf("patch Argo CD application %q in namespace %q: %w", appName, s.namespace, err)
	}
	return nil
}

// RepoURLs lists the Applications in the configured namespace, mapping each name
// to the repoURLs of its source(s): spec.source for a single-source Application
// and every spec.sources entry for a multi-source one. An Application with no
// source still appears, with no URLs.
func (s *Syncer) RepoURLs(ctx context.Context) (map[string][]string, error) {
	list, err := s.client.Resource(ApplicationsGVR).Namespace(s.namespace).
		List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list Argo CD applications in namespace %q: %w", s.namespace, err)
	}
	apps := make(map[string][]string, len(list.Items))
	for i := range list.Items {
		apps[list.Items[i].GetName()] = sourceRepoURLs(&list.Items[i])
	}
	return apps, nil
}

// sourceRepoURLs returns the repoURL of the Application's spec.source and of each
// spec.sources entry.
func sourceRepoURLs(u *unstructured.Unstructured) []string {
	var urls []string
	if repoURL, _, _ := unstructured.NestedString(u.Object, "spec", "source", "repoURL"); repoURL != "" {
		urls = append(urls, repoURL)
	}
	sources, _, _ := unstructured.NestedSlice(u.Object, "spec", "sources")
	for _, src := range sources {
		if m, ok := src.(map[string]any); ok {
			if repoURL, _, _ := unstructured.NestedString(m, "repoURL"); repoURL != "" {
				urls = append(urls, repoURL)
			}
		}
	}
	return urls
}
