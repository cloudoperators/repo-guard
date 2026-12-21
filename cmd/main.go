// SPDX-FileCopyrightText: 2024 SAP SE or an SAP affiliate company and Greenhouse contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	_ "k8s.io/client-go/plugin/pkg/client/auth"

	"sigs.k8s.io/controller-runtime/pkg/cache"

	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics/server"

	greenhousesapv1alpha1 "github.com/cloudoperators/greenhouse/api/v1alpha1"

	repoguardsapv1 "github.com/cloudoperators/repo-guard/api/v1"
	"github.com/cloudoperators/repo-guard/internal/controller"
	"github.com/cloudoperators/repo-guard/internal/facts"
	//+kubebuilder:scaffold:imports
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	utilruntime.Must(greenhousesapv1alpha1.AddToScheme(scheme))
	utilruntime.Must(repoguardsapv1.AddToScheme(scheme))

	//+kubebuilder:scaffold:scheme
}

func main() {
	var metricsAddr string
	var probeAddr string
	var currentNamespace string
	var maxConcurrentReconciles int
	var leaderElect bool
	var leaderElectionID string
	var repoScannerEnabled bool
	var repoScannerGithubs string
	var repoScannerChunkSize int
	var repoScannerInterval time.Duration
	var repoScannerFactsConfig string

	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "The address the metric endpoint binds to.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8082", "The address the probe endpoint binds to.")
	flag.StringVar(&currentNamespace, "namespace", "", "Current namespace so that manager will set as default namespace")
	flag.IntVar(&maxConcurrentReconciles, "max-concurrent-reconciles", 10, "The maximum number of concurrent Reconciles which can be run.")
	flag.BoolVar(&leaderElect, "leader-elect", false, "Enable leader election for controller manager.")
	flag.StringVar(&leaderElectionID, "leader-election-id", "repo-guard.cloudoperators.dev", "Name of the leader election Lease resource.")
	flag.BoolVar(&repoScannerEnabled, "repo-scanner-enabled", false,
		"Enable the repository fact scanner for organizations referenced by a GithubOrganizationRuleset with a repositorySelector.")
	flag.StringVar(&repoScannerGithubs, "repo-scanner-githubs", "",
		"Comma-separated main=scanner pairs mapping each main Github CR to the read-only Github CR used for scanning, e.g. com=com-scanner.")
	flag.IntVar(&repoScannerChunkSize, "repo-scanner-chunk-size", 50, "Repositories scanned per reconcile.")
	flag.DurationVar(&repoScannerInterval, "repo-scanner-interval", 6*time.Hour, "Time between the end of one full scan pass and the start of the next.")
	flag.StringVar(&repoScannerFactsConfig, "repo-scanner-facts-config", "",
		"Path to the facts config (nonCodeLanguages, probes). Built-in defaults when empty.")
	opts := zap.Options{
		Development: true,
	}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	if os.Getenv("POD_NAMESPACE") != "" {
		controller.OperatorNamespace = os.Getenv("POD_NAMESPACE")
	} else if currentNamespace != "" {
		controller.OperatorNamespace = currentNamespace
	}

	resyncPeriod := time.Duration(30 * time.Minute)
	mgrOpts := ctrl.Options{
		Scheme: scheme,
		Cache: cache.Options{
			SyncPeriod: &resyncPeriod,
		},
		Metrics: server.Options{BindAddress: metricsAddr},

		HealthProbeBindAddress: probeAddr,
		LeaderElection:         leaderElect,
		LeaderElectionID:       leaderElectionID,
	}

	if currentNamespace != "" {
		mgrOpts.Cache.DefaultNamespaces = map[string]cache.Config{currentNamespace: cache.Config{}}
	}

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), mgrOpts)
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	if err := controller.SetupFieldIndexes(mgr); err != nil {
		setupLog.Error(err, "unable to create index for GithubAccountLink")
		os.Exit(1)
	}

	if err = (&controller.GithubReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "Github")
		os.Exit(1)
	}

	if err = (&controller.GithubTeamReconciler{
		Client:                  mgr.GetClient(),
		Scheme:                  mgr.GetScheme(),
		MaxConcurrentReconciles: maxConcurrentReconciles,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "GithubTeam")
		os.Exit(1)
	}

	if err = (&controller.GithubOrganizationReconciler{
		Client:                  mgr.GetClient(),
		Scheme:                  mgr.GetScheme(),
		MaxConcurrentReconciles: maxConcurrentReconciles,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "GithubOrganization")
		os.Exit(1)
	}
	if err = (&controller.LDAPGroupProviderReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "LDAPGroupProvider")
		os.Exit(1)
	}
	if err = (&controller.ClusterLDAPGroupProviderReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "ClusterLDAPGroupProvider")
		os.Exit(1)
	}
	if err = (&controller.GithubAccountLinkReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "GithubAccountLink")
		os.Exit(1)
	}
	if err = (&controller.GenericExternalMemberProviderReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "GenericExternalMemberProvider")
		os.Exit(1)
	}
	if err = (&controller.ClusterGenericExternalMemberProviderReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "ClusterGenericExternalMemberProvider")
		os.Exit(1)
	}
	if err = (&controller.StaticMemberProviderReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "StaticMemberProvider")
		os.Exit(1)
	}
	if err = (&controller.ClusterStaticMemberProviderReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "ClusterStaticMemberProvider")
		os.Exit(1)
	}
	var scannerOpts controller.RepoScannerOptions
	var factsConfig *facts.Config
	if repoScannerEnabled {
		scannerOpts, err = repoScannerOptions(repoScannerGithubs, repoScannerChunkSize, repoScannerInterval, repoScannerFactsConfig)
		if err != nil {
			setupLog.Error(err, "invalid repository scanner configuration")
			os.Exit(1)
		}
		factsConfig = &scannerOpts.Facts
	}
	if err = (&controller.GithubOrganizationRulesetReconciler{
		Client:                  mgr.GetClient(),
		Scheme:                  mgr.GetScheme(),
		MaxConcurrentReconciles: maxConcurrentReconciles,
		FactsConfig:             factsConfig,
		APIReader:               mgr.GetAPIReader(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "GithubOrganizationRuleset")
		os.Exit(1)
	}
	if repoScannerEnabled {
		setupLog.Info("repository fact scanner enabled", "githubs", scannerOpts.ScannerGithubs,
			"chunkSize", scannerOpts.ChunkSize, "interval", scannerOpts.Interval)
		if err = (&controller.GithubOrgRepositoryScanSyncReconciler{Client: mgr.GetClient()}).SetupWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "GithubOrgRepositoryScanSync")
			os.Exit(1)
		}
		if err = (&controller.GithubOrgRepositoryScanReconciler{
			Client:                  mgr.GetClient(),
			Options:                 scannerOpts,
			APIReader:               mgr.GetAPIReader(),
			MaxConcurrentReconciles: maxConcurrentReconciles,
		}).SetupWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "GithubOrgRepositoryScan")
			os.Exit(1)
		}
	}
	//+kubebuilder:scaffold:builder

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	setupLog.Info("starting manager")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}

// repoScannerOptions parses and validates the repository scanner flags.
func repoScannerOptions(githubs string, chunkSize int, interval time.Duration, factsConfig string) (controller.RepoScannerOptions, error) {
	opts := controller.RepoScannerOptions{
		ScannerGithubs: map[string]string{},
		ChunkSize:      chunkSize,
		Interval:       interval,
		Facts:          facts.DefaultConfig(),
	}
	for pair := range strings.SplitSeq(githubs, ",") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		main, scanner, ok := strings.Cut(pair, "=")
		main, scanner = strings.TrimSpace(main), strings.TrimSpace(scanner)
		if !ok || main == "" || scanner == "" {
			return opts, fmt.Errorf("--repo-scanner-githubs: %q is not a main=scanner pair", pair)
		}
		if main == scanner {
			return opts, fmt.Errorf("--repo-scanner-githubs: %q must map to a separate read-only Github CR", main)
		}
		opts.ScannerGithubs[main] = scanner
	}
	if len(opts.ScannerGithubs) == 0 {
		return opts, errors.New("--repo-scanner-githubs is required when the repository scanner is enabled")
	}
	if chunkSize <= 0 || interval <= 0 {
		return opts, errors.New("--repo-scanner-chunk-size and --repo-scanner-interval must be positive")
	}
	if factsConfig != "" {
		cfg, err := facts.LoadConfig(factsConfig)
		if err != nil {
			return opts, err
		}
		opts.Facts = cfg
	}
	return opts, nil
}
