/*
Copyright 2020 The Flux authors

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"crypto/tls"
	"fmt"
	"os"
	"time"

	"github.com/dgraph-io/badger/v4"
	flag "github.com/spf13/pflag"
	"github.com/spiffe/go-spiffe/v2/workloadapi"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	_ "k8s.io/client-go/plugin/pkg/client/auth/gcp"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	artifactstorage "github.com/fluxcd/pkg/artifact/storage"
	"github.com/fluxcd/pkg/auth"
	pkgcache "github.com/fluxcd/pkg/cache"
	"github.com/fluxcd/pkg/runtime/acl"
	"github.com/fluxcd/pkg/runtime/client"
	helper "github.com/fluxcd/pkg/runtime/controller"
	"github.com/fluxcd/pkg/runtime/events"
	feathelper "github.com/fluxcd/pkg/runtime/features"
	"github.com/fluxcd/pkg/runtime/leaderelection"
	"github.com/fluxcd/pkg/runtime/logger"
	"github.com/fluxcd/pkg/runtime/metrics"
	"github.com/fluxcd/pkg/runtime/pprof"
	"github.com/fluxcd/pkg/runtime/probes"
	"github.com/fluxcd/pkg/spiffe"
	"github.com/spiffe/go-spiffe/v2/exp/brokerapi"

	// +kubebuilder:scaffold:imports

	imagev1 "github.com/fluxcd/image-reflector-controller/api/v1"
	"github.com/fluxcd/image-reflector-controller/internal/controller"
	"github.com/fluxcd/image-reflector-controller/internal/database"
	"github.com/fluxcd/image-reflector-controller/internal/features"
	"github.com/fluxcd/image-reflector-controller/internal/registry"
	tagstorage "github.com/fluxcd/image-reflector-controller/internal/storage"
)

const (
	controllerName = "image-reflector-controller"
	discardRatio   = 0.7
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	utilruntime.Must(imagev1.AddToScheme(scheme))
	// +kubebuilder:scaffold:scheme
}

func main() {
	const (
		tokenCacheDefaultMaxSize = 100
	)

	var (
		metricsAddr                    string
		eventsAddr                     string
		healthAddr                     string
		clientOptions                  client.Options
		logOptions                     logger.Options
		leaderElectionOptions          leaderelection.Options
		watchOptions                   helper.WatchOptions
		storagePath                    string
		storageValueLogFileSize        int64
		storageCompressionThresholdKiB int
		gcInterval                     uint16 // max value is 65535 minutes (~ 45 days) which is well under the maximum time.Duration
		concurrent                     int
		aclOptions                     acl.Options
		rateLimiterOptions             helper.RateLimiterOptions
		featureGates                   feathelper.FeatureGates
		tokenCacheOptions              pkgcache.TokenFlags
		defaultServiceAccount          string
		requeueDependency              time.Duration
		authorizedEventServers         []string
		spiffeBrokerEndpoint           string
		spiffeBrokerIDs                []string
	)

	flag.StringVar(&metricsAddr, "metrics-addr", ":8080", "The address the metric endpoint binds to.")
	flag.StringVar(&eventsAddr, "events-addr", "", "The address of the events receiver.")
	flag.StringVar(&healthAddr, "health-addr", ":9440", "The address the health endpoint binds to.")
	flag.StringVar(&storagePath, "storage-path", "/data", "Where to store the persistent database of image metadata")
	flag.Int64Var(&storageValueLogFileSize, "storage-value-log-file-size", 1<<28, "Set the Badger database's memory mapped value log file size in bytes. Effective memory usage is about two times this size.")
	flag.IntVar(&storageCompressionThresholdKiB, "storage-compression-threshold", 64, "Minimum uncompressed tag data size in KiB before filesystem storage compresses it.")
	flag.Uint16Var(&gcInterval, "gc-interval", 10, "The number of minutes to wait between garbage collections. 0 disables the garbage collector.")
	flag.IntVar(&concurrent, "concurrent", 4, "The number of concurrent resource reconciles.")
	flag.DurationVar(&requeueDependency, "requeue-dependency", 30*time.Second, "The interval at which failing dependencies are reevaluated.")

	clientOptions.BindFlags(flag.CommandLine)
	logOptions.BindFlags(flag.CommandLine)
	leaderElectionOptions.BindFlags(flag.CommandLine)
	aclOptions.BindFlags(flag.CommandLine)
	rateLimiterOptions.BindFlags(flag.CommandLine)
	featureGates.BindFlags(flag.CommandLine)
	watchOptions.BindFlags(flag.CommandLine)
	tokenCacheOptions.BindFlags(flag.CommandLine, tokenCacheDefaultMaxSize)
	flag.StringVar(&defaultServiceAccount, auth.ControllerFlagDefaultServiceAccount,
		"", "Default service account to use for workload identity when not specified in resources.")
	flag.StringArrayVar(&authorizedEventServers, spiffe.ControllerFlagAuthorizedEventServerSPIFFEID, nil,
		"SPIFFE ID of an event server authorized to receive events. Can be repeated.")
	flag.StringVar(&spiffeBrokerEndpoint, spiffe.ControllerFlagSPIFFEBrokerEndpoint, "",
		"The gRPC URL of the SPIFFE Broker endpoint.")
	flag.StringArrayVar(&spiffeBrokerIDs, spiffe.ControllerFlagSPIFFEBrokerID, nil,
		"SPIFFE ID of the SPIFFE Broker endpoint. Can be repeated.")

	flag.Parse()

	logger.SetLogger(logger.NewLogger(logOptions))

	ctx := ctrl.SetupSignalHandler()

	if err := featureGates.WithLogger(setupLog).SupportedFeatures(features.FeatureGates()); err != nil {
		setupLog.Error(err, "unable to load feature gates")
		os.Exit(1)
	}

	useFilesystemStorage, err := features.Enabled(features.FluxStorage)
	if err != nil {
		setupLog.Error(err, "unable to check feature gate "+features.FluxStorage)
		os.Exit(1)
	}
	if useFilesystemStorage && storageCompressionThresholdKiB <= 0 {
		setupLog.Error(fmt.Errorf("value must be greater than zero"), "invalid --storage-compression-threshold")
		os.Exit(1)
	}

	if err := tagstorage.ReconcileFormat(storagePath, useFilesystemStorage); err != nil {
		setupLog.Error(err, "unable to reconcile storage format")
		os.Exit(1)
	}

	var db tagstorage.Database
	var artifactStorage *artifactstorage.Storage
	var badgerDB *badger.DB
	if useFilesystemStorage {
		artifactStorage = &artifactstorage.Storage{BasePath: storagePath}
		db = tagstorage.NewFilesystemDatabase(artifactStorage, storageCompressionThresholdKiB*1024)
	} else {
		badgerOpts := badger.DefaultOptions(storagePath)
		badgerOpts.ValueLogFileSize = storageValueLogFileSize
		badgerDB, err = badger.Open(badgerOpts)
		if err != nil {
			setupLog.Error(err, "unable to open the Badger database")
			os.Exit(1)
		}
		defer badgerDB.Close()
		db = database.NewBadgerDatabase(badgerDB)
	}

	watchNamespace := ""
	if !watchOptions.AllNamespaces {
		watchNamespace = os.Getenv("RUNTIME_NAMESPACE")
	}

	var disableCacheFor []ctrlclient.Object
	shouldCache, err := features.Enabled(features.CacheSecretsAndConfigMaps)
	if err != nil {
		setupLog.Error(err, "unable to check feature gate "+features.CacheSecretsAndConfigMaps)
		os.Exit(1)
	}
	if !shouldCache {
		disableCacheFor = append(disableCacheFor, &corev1.Secret{}, &corev1.ConfigMap{})
	}

	restConfig := client.GetConfigOrDie(clientOptions)

	watchSelector, err := helper.GetWatchSelector(watchOptions)
	if err != nil {
		setupLog.Error(err, "unable to configure watch label selector for manager")
		os.Exit(1)
	}

	leaderElectionID := fmt.Sprintf("%s-leader-election", controllerName)
	if watchOptions.LabelSelector != "" {
		leaderElectionID = leaderelection.GenerateID(leaderElectionID, watchOptions.LabelSelector)
	}

	mgrConfig := ctrl.Options{
		Scheme:                        scheme,
		HealthProbeBindAddress:        healthAddr,
		LeaderElection:                leaderElectionOptions.Enable,
		LeaderElectionReleaseOnCancel: leaderElectionOptions.ReleaseOnCancel,
		LeaseDuration:                 &leaderElectionOptions.LeaseDuration,
		Logger:                        ctrl.Log,
		RenewDeadline:                 &leaderElectionOptions.RenewDeadline,
		RetryPeriod:                   &leaderElectionOptions.RetryPeriod,
		LeaderElectionID:              leaderElectionID,
		Client: ctrlclient.Options{
			Cache: &ctrlclient.CacheOptions{
				DisableFor: disableCacheFor,
			},
		},
		Cache: ctrlcache.Options{
			ByObject: map[ctrlclient.Object]ctrlcache.ByObject{
				&imagev1.ImageRepository{}: {Label: watchSelector},
				&imagev1.ImagePolicy{}:     {Label: watchSelector},
			},
		},
		Metrics: metricsserver.Options{
			BindAddress:   metricsAddr,
			ExtraHandlers: pprof.GetHandlers(),
		},
		Controller: config.Controller{
			RecoverPanic:            new(true),
			MaxConcurrentReconciles: concurrent,
		},
	}

	if watchNamespace != "" {
		mgrConfig.Cache.DefaultNamespaces = map[string]ctrlcache.Config{
			watchNamespace: {},
		}
	}

	mgr, err := ctrl.NewManager(restConfig, mgrConfig)
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	if gcInterval > 0 {
		gcIntervalDuration := time.Duration(gcInterval) * time.Minute
		if useFilesystemStorage {
			if err := mgr.Add(tagstorage.NewFilesystemGarbageCollector("filesystem-storage-gc", artifactStorage, mgr.GetClient(), gcIntervalDuration)); err != nil {
				setupLog.Error(err, "unable to add filesystem storage GC to manager")
				os.Exit(1)
			}
		} else {
			if err := mgr.Add(database.NewBadgerGarbageCollector("badger-gc", badgerDB, gcIntervalDuration, discardRatio)); err != nil {
				setupLog.Error(err, "unable to add Badger GC to manager")
				os.Exit(1)
			}
		}
	} else if useFilesystemStorage {
		setupLog.V(1).Info("filesystem storage garbage collector is disabled")
	} else {
		setupLog.V(1).Info("Badger garbage collector is disabled")
	}

	probes.SetupChecks(mgr, setupLog)

	var eventTLSConfig *tls.Config
	var spiffeBroker *brokerapi.Client
	if len(authorizedEventServers) > 0 || os.Getenv(brokerapi.SocketEnv) != "" || spiffeBrokerEndpoint != "" || len(spiffeBrokerIDs) > 0 {
		source, err := workloadapi.NewX509Source(ctx)
		if err != nil {
			setupLog.Error(err, "unable to create SPIFFE X.509 source")
			os.Exit(1)
		}
		defer func() {
			if err := source.Close(); err != nil {
				setupLog.Error(err, "unable to close SPIFFE X.509 source")
			}
		}()

		if len(authorizedEventServers) > 0 {
			eventTLSConfig, err = spiffe.BuildTLSConfig(source, authorizedEventServers...)
			if err != nil {
				setupLog.Error(err, "unable to configure SPIFFE mTLS for the event server")
				os.Exit(1)
			}
			setupLog.Info("event server will use inter-controller mTLS via SPIFFE", "spiffeIDs", authorizedEventServers)
		}

		if os.Getenv(brokerapi.SocketEnv) != "" || spiffeBrokerEndpoint != "" || len(spiffeBrokerIDs) > 0 {
			var opts []brokerapi.ClientOption
			if spiffeBrokerEndpoint != "" {
				opts = append(opts, brokerapi.WithAddr(spiffeBrokerEndpoint))
			}
			spiffeBroker, err = spiffe.NewBrokerAPIClient(ctx, spiffeBrokerIDs, source, opts...)
			if err != nil {
				setupLog.Error(err, "unable to create SPIFFE Broker client")
				os.Exit(1)
			}
			defer func() {
				if err := spiffeBroker.Close(); err != nil {
					setupLog.Error(err, "unable to close SPIFFE Broker client")
				}
			}()
			setupLog.Info("SPIFFE Broker API",
				"endpoint", spiffeBrokerEndpoint, "spiffeIDs", spiffeBrokerIDs)
		}
	}

	eventRecorderOpts := []events.RecorderOption{events.WithManager(mgr)}
	if eventTLSConfig != nil {
		eventRecorderOpts = append(eventRecorderOpts, events.WithTLSConfig(eventTLSConfig))
	}
	eventRecorder, err := events.NewRecorder(ctrl.Log, eventsAddr, controllerName, eventRecorderOpts...)
	if err != nil {
		setupLog.Error(err, "unable to create event recorder")
		os.Exit(1)
	}

	metricsH := helper.NewMetrics(mgr, metrics.MustMakeRecorder(), imagev1.ImageFinalizer)

	var tokenCache *pkgcache.TokenCache
	if tokenCacheOptions.MaxSize > 0 {
		var err error
		tokenCache, err = pkgcache.NewTokenCache(tokenCacheOptions.MaxSize,
			pkgcache.WithMaxDuration(tokenCacheOptions.MaxDuration),
			pkgcache.WithMetricsRegisterer(ctrlmetrics.Registry),
			pkgcache.WithMetricsPrefix("gotk_token_"))
		if err != nil {
			setupLog.Error(err, "unable to create token cache")
			os.Exit(1)
		}
	}

	authOptionsGetter := &registry.AuthOptionsGetter{
		Client:                mgr.GetClient(),
		TokenCache:            tokenCache,
		DefaultServiceAccount: defaultServiceAccount,
		SPIFFEBroker:          spiffeBroker,
	}

	if err := (&controller.ImageRepositoryReconciler{
		Client:            mgr.GetClient(),
		Recorder:          eventRecorder,
		Metrics:           metricsH,
		Database:          db,
		ControllerName:    controllerName,
		TokenCache:        tokenCache,
		AuthOptionsGetter: authOptionsGetter,
	}).SetupWithManager(mgr, controller.ImageRepositoryReconcilerOptions{
		RateLimiter: helper.GetRateLimiter(rateLimiterOptions),
	}); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", imagev1.ImageRepositoryKind)
		os.Exit(1)
	}
	if err := (&controller.ImagePolicyReconciler{
		Client:                    mgr.GetClient(),
		Recorder:                  eventRecorder,
		Metrics:                   metricsH,
		Database:                  db,
		ACLOptions:                aclOptions,
		ControllerName:            controllerName,
		AuthOptionsGetter:         authOptionsGetter,
		TokenCache:                tokenCache,
		DependencyRequeueInterval: requeueDependency,
	}).SetupWithManager(mgr, controller.ImagePolicyReconcilerOptions{
		RateLimiter: helper.GetRateLimiter(rateLimiterOptions),
	}); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", imagev1.ImagePolicyKind)
		os.Exit(1)
	}
	// +kubebuilder:scaffold:builder

	setupLog.Info("starting manager")
	if err := mgr.Start(ctx); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}
