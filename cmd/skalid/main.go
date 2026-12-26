// Command skalid is the skali control plane: the client-facing REST API
// (Studio, skali CLI, future native clients) plus the controller that compiles
// services into Kubernetes objects and reads status back.
//
// Besides serving (the default), the binary carries the operator commands —
// one artifact to deploy and exec into:
//
//	skalid [serve]                          run the control plane (REST API + controller)
//	skalid user create|list|set-role|delete manage app users (there is no signup endpoint)
//	skalid migrate up|status                apply / inspect database migrations
//	skalid seed [--reset]                   fabricate development data for the Studio
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Hinkolas/skali/internal/api"
	"github.com/Hinkolas/skali/internal/artifactstore"
	"github.com/Hinkolas/skali/internal/auth"
	"github.com/Hinkolas/skali/internal/backup"
	"github.com/Hinkolas/skali/internal/buildstore"
	"github.com/Hinkolas/skali/internal/bundle"
	"github.com/Hinkolas/skali/internal/config"
	"github.com/Hinkolas/skali/internal/dbstore"
	"github.com/Hinkolas/skali/internal/deploy"
	"github.com/Hinkolas/skali/internal/edge/edgeobserve"
	"github.com/Hinkolas/skali/internal/edge/edgeprobe"
	"github.com/Hinkolas/skali/internal/feed"
	"github.com/Hinkolas/skali/internal/journal"
	"github.com/Hinkolas/skali/internal/kube"
	"github.com/Hinkolas/skali/internal/metrics"
	"github.com/Hinkolas/skali/internal/module"
	"github.com/Hinkolas/skali/internal/module/app"
	"github.com/Hinkolas/skali/internal/module/bucket"
	"github.com/Hinkolas/skali/internal/module/database"
	"github.com/Hinkolas/skali/internal/netwait"
	"github.com/Hinkolas/skali/internal/obs"
	"github.com/Hinkolas/skali/internal/observe"
	"github.com/Hinkolas/skali/internal/podexec"
	"github.com/Hinkolas/skali/internal/project"
	"github.com/Hinkolas/skali/internal/proxytrust"
	"github.com/Hinkolas/skali/internal/reconcile"
	"github.com/Hinkolas/skali/internal/registry"
	"github.com/Hinkolas/skali/internal/registrytoken"
	"github.com/Hinkolas/skali/internal/rotation"
	"github.com/Hinkolas/skali/internal/runtimelogs"
	"github.com/Hinkolas/skali/internal/sqlrunner"
	"github.com/Hinkolas/skali/internal/sqlsession"
	"github.com/Hinkolas/skali/internal/store"
	"github.com/Hinkolas/skali/internal/studio"
	"github.com/Hinkolas/skali/internal/substrate"
	"github.com/Hinkolas/skali/internal/substrate/cnpg"
	"github.com/Hinkolas/skali/internal/substrate/seaweed"
	"github.com/Hinkolas/skali/internal/updates"
	"github.com/Hinkolas/skali/internal/valuestore"
	versionpkg "github.com/Hinkolas/skali/internal/version"
	"github.com/Hinkolas/skali/internal/workstats"
)

const serviceName = "skalid"

// Shutdown is bounded end to end: the bundle's termination grace period
// (bundle.SkalidTerminationGrace) covers all of it with margin, and the
// Recreate strategy starts the next daemon only after this one exited.
const (
	// drainTimeout bounds the first phase: the HTTP server stops
	// accepting, and running deployment completions finish.
	drainTimeout = 20 * time.Second
	// requestGrace is how long in-flight requests keep their context once
	// shutdown begins. Event streams never go idle on their own; after the
	// grace their contexts end, so the drain does not wait them out.
	requestGrace = 5 * time.Second
	// stopTimeout bounds the second phase: the cancelled loops and any
	// completion the drain cut short return.
	stopTimeout = 5 * time.Second
)

func main() {
	if err := run(); err != nil {
		slog.Error("fatal", "service", serviceName, "err", err)
		os.Exit(1)
	}
}

func run() error {
	args := os.Args[1:]
	if len(args) == 0 || args[0] == "serve" {
		return runServe()
	}
	switch args[0] {
	case "user":
		return runUser(args[1:])
	case "migrate":
		return runMigrate(args[1:])
	case "seed":
		return runSeed(args[1:])
	case "backup-worker":
		// The in-Job data mover; never invoked by operators directly, so it
		// stays out of the unknown-command listing.
		return backup.RunWorker(args[1:])
	case "net-wait":
		// The release Job's reachability wait (an init container); internal
		// like backup-worker.
		return netwait.Run(args[1:])
	case "sql-runner":
		// The JSON engine of skali sql sessions, run inside their client
		// pod; internal like backup-worker. It owns its exit status (psql's
		// codes) and stdout, so it bypasses the fatal log line.
		os.Exit(sqlrunner.Main(args[1:], os.Stdin, os.Stdout, os.Stderr))
		return nil
	default:
		return fmt.Errorf("unknown command %q (available: serve, user, migrate, seed)", args[0])
	}
}

func runServe() error {
	ctx := context.Background()

	cfg, err := config.Load[config.API](ctx)
	if err != nil {
		return err
	}

	shutdownObs, err := obs.Init(ctx, obs.Options{
		ServiceName: serviceName,
		LogLevel:    cfg.LogLevel,
		LogFormat:   cfg.LogFormat,
		LogOutput:   cfg.LogOutput,
		LogFile:     cfg.LogFile,
	})
	if err != nil {
		return err
	}
	defer shutdownWithin(shutdownObs, 5*time.Second)

	pool, err := store.NewPool(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	st := store.NewStore(pool)
	defer st.Close()

	// The installation identity is minted with the database (migration
	// 00015); serving without it would leave clients unable to tell a
	// reinstall from an expired session, so an unmigrated database fails
	// here instead of per request.
	instanceID, err := st.GetInstanceIdentity(ctx)
	if err != nil {
		return fmt.Errorf("read instance identity (is the database migrated?): %w", err)
	}

	authSvc, err := auth.New(st, auth.Config{Secret: cfg.AuthSecret, ReauthWindow: cfg.ReauthWindow})
	if err != nil {
		return err
	}
	projectSvc := project.New(st)
	valueSvc, err := valuestore.New(st, cfg.AuthSecret)
	if err != nil {
		return err
	}
	artifactSvc := artifactstore.New(st)
	buildSvc := buildstore.New(st)
	deploySvc := deploy.New(st, valueSvc, artifactSvc, versionpkg.Version)
	// One feed for the project stream: the services publish what they
	// commit, the stream handler fans it out.
	projectFeed := feed.NewProjects()
	projectSvc.SetFeed(projectFeed)
	deploySvc.SetFeed(projectFeed)
	if err := deploySvc.ReserveHostnames(ctx, cfg.ReservedHosts); err != nil {
		return err
	}
	backupTargets, err := backup.NewTargetStore(st, cfg.AuthSecret)
	if err != nil {
		return err
	}

	// The managed-registry client; an empty SKALI_REGISTRY_HOST disables
	// the build and import surfaces (API-only or values-only development).
	registryClient := &registry.Client{
		Host:     cfg.RegistryHost,
		Endpoint: cfg.RegistryEndpoint,
		PushHost: cfg.RegistryPushHost,
		Insecure: cfg.RegistryInsecure,
	}

	// The registry token signer exists only on installations whose registry
	// requires token auth (production); skalid then serves the token realm
	// and self-issues pull tokens for digest verification.
	var tokenSigner *registrytoken.Signer
	if cfg.RegistryTokenKey != "" {
		tokenSigner, err = registrytoken.LoadSigner([]byte(cfg.RegistryTokenKey))
		if err != nil {
			return err
		}
		registryClient.TokenSource = func(repository string, actions []string) (string, error) {
			access := []registrytoken.Access{{Type: "repository", Name: repository, Actions: actions}}
			return tokenSigner.Mint(registrytoken.Service, registrytoken.Issuer, access,
				time.Now(), registrytoken.TokenTTL)
		}
	}

	// A fresh executor identity per boot: recovery fails attempts owned by
	// executors that no longer exist.
	executorID, err := uuid.NewV7()
	if err != nil {
		return fmt.Errorf("generate executor id: %w", err)
	}
	journalSvc := journal.NewService(st, executorID.String())
	if failed, err := journalSvc.RecoverOnBoot(ctx); err != nil {
		return fmt.Errorf("recover journal: %w", err)
	} else if failed > 0 {
		slog.InfoContext(ctx, "recovered orphaned attempts", "failed", failed)
	}

	// Every Kubernetes request's latency and request-budget wait is
	// accounted from here on (see workstats).
	workstats.RegisterClientHooks()

	// Cluster access is optional in development: without SKALI_KUBECONFIG or
	// in-cluster credentials skalid runs API-only, observation reports
	// unknown, and the reconcile workers idle.
	budget := kube.RequestBudget{QPS: cfg.KubeQPS, Burst: cfg.KubeBurst}
	kubeClient, err := kube.NewWithBudget(cfg.KubeconfigPath, budget)
	if err != nil {
		if !errors.Is(err, kube.ErrNoCluster) {
			return err
		}
		slog.InfoContext(ctx, "no cluster configuration resolved; running API-only")
	}

	if kubeClient != nil {
		if err := kubeClient.CheckNamespaceBaseline(ctx); err != nil {
			return err
		}
		go kubeClient.MonitorOwnershipProtection(ctx)
	}

	// The production service modules.
	registry := module.NewRegistry()
	if err := registry.Register(app.Module{Certificates: cfg.CertManager}); err != nil {
		return fmt.Errorf("register application module: %w", err)
	}
	if err := registry.Register(database.Module{}); err != nil {
		return fmt.Errorf("register database module: %w", err)
	}
	if err := registry.Register(bucket.Module{Certificates: cfg.CertManager}); err != nil {
		return fmt.Errorf("register bucket module: %w", err)
	}

	observed := observe.NewStore(nil)
	var kernel *reconcile.Kernel
	var source *observe.KubeSource
	if kubeClient != nil {
		source = observe.NewKubeSource(kubeClient, observed, observe.SourceOptions{
			Resync:         cfg.ReconcileResync,
			StaleThreshold: cfg.StaleThreshold,
			Enqueue:        func(environmentID uuid.UUID, reason string) { kernel.EnqueueFor(environmentID, reason) },
			Dynamic:        append(cnpg.ObserveKinds(), edgeobserve.Kinds(cfg.CertManager)...),
		})
		// Passes read the objects they apply from the watch caches.
		kubeClient.UseObjectCache(source)
	}
	kernelDeps := reconcile.Deps{
		Store:    st,
		Deploy:   deploySvc,
		Values:   valueSvc,
		Journal:  journalSvc,
		Registry: registry,
		Observed: observed,
		Source:   source,
	}
	if kubeClient != nil {
		kernelDeps.Cluster = kubeClient
		kernelDeps.LiveRouteHosts = kubeClient.LiveRouteHosts
		kernelDeps.JobLogs = kubeClient.TailJobLogs
		kernelDeps.RefreshObservation = source.Refresh
		// Release Jobs wait for their services in the daemon's own image
		// (skalid net-wait). The image only changes with a rollout of
		// skalid itself, which restarts this process, so one successful
		// lookup is cached.
		var waitImageMu sync.Mutex
		waitImage := ""
		kernelDeps.WaitImage = func(ctx context.Context) (string, error) {
			waitImageMu.Lock()
			defer waitImageMu.Unlock()
			if waitImage != "" {
				return waitImage, nil
			}
			image, err := bundle.SkalidImage(ctx, kubeClient.Clientset, cfg.BackupWorkerImage)
			if err != nil {
				return "", err
			}
			waitImage = image
			return waitImage, nil
		}
		if cfg.CertManager {
			kernelDeps.RetryCertificate = func(ctx context.Context, ref kube.ObjectRef, promoted time.Time) (bool, error) {
				return edgeobserve.RetryFailedCertificate(ctx, kubeClient.Dynamic, kubeClient.Metadata, ref, promoted)
			}
			kernelDeps.IssuedNames = func(ctx context.Context, namespace, secretName string) ([]string, error) {
				return edgeobserve.IssuedNames(ctx, kubeClient.Metadata, namespace, secretName)
			}
			kernelDeps.InspectCertificate = func(ctx context.Context, ref kube.ObjectRef) (*module.CertificateStatus, map[string]string, error) {
				return edgeobserve.InspectCertificate(ctx, kubeClient.Dynamic, ref)
			}
			// The edge probe tells a route domain that is still elsewhere
			// (a migration in progress) from one whose issuance is failing.
			// The local platform runs without it (see Config.EdgeProbe): a
			// nil ProbeDomain gates rollouts on issuance alone.
			if cfg.EdgeProbe {
				prober := edgeprobe.New(instanceID.String(), versionpkg.Version)
				kernelDeps.ProbeDomain = prober.Probe
				go selfProbe(ctx, prober, cfg.ReservedHosts)
			}
		}
	}
	if !cfg.ManagedCluster {
		// Intercept EndpointSlices route to the host machine; skalid runs
		// in-cluster on the local platform, where k3d publishes the name
		// through CoreDNS. The address is stable for the cluster's life,
		// so one successful lookup is cached.
		var hostGatewayMu sync.Mutex
		hostGateway := ""
		kernelDeps.HostGateway = func(ctx context.Context) (string, error) {
			hostGatewayMu.Lock()
			defer hostGatewayMu.Unlock()
			if hostGateway != "" {
				return hostGateway, nil
			}
			addresses, err := net.DefaultResolver.LookupHost(ctx, "host.k3d.internal")
			if err != nil {
				return "", fmt.Errorf("resolve host.k3d.internal: %w", err)
			}
			if len(addresses) == 0 {
				return "", fmt.Errorf("host.k3d.internal resolved to no addresses")
			}
			hostGateway = addresses[0]
			return hostGateway, nil
		}
	}
	// The platform substrate controller runs beside the kernel with its own
	// queue: it owns pools, tenants, the object store, and credentials in
	// skali-platform and pokes the kernel when a claim's outputs become
	// ready. The kernel records desired claims through it (Deps.Claims).
	var substrateCtl *substrate.Controller
	if kubeClient != nil {
		substrateCtl = substrate.New(substrate.Deps{
			DB:       dbstore.New(st),
			Cluster:  substrate.KubeCluster{Client: kubeClient},
			Observed: observed,
			Seaweed:  seaweed.NewClient(kubeClient, substrate.Namespace),
			Enqueue:  func(environmentID uuid.UUID) { kernel.EnqueueFor(environmentID, reconcile.ReasonSubstrate) },
		}, substrate.Config{
			Managed:      cfg.ManagedCluster,
			RegistryS3:   cfg.RegistryS3,
			Capabilities: cfg.Capabilities,
			Resync:       cfg.ReconcileResync,
		})
		kernelDeps.Claims = substrateCtl
		deploySvc.SetBucketUsage(substrateCtl)
		kernelDeps.SubstrateQueue = substrateCtl.QueueStats
	}
	reconcileCfg := reconcile.Config{
		Resync:             cfg.ReconcileResync,
		Audit:              cfg.ReconcileAudit,
		RolloutDeadline:    cfg.RolloutDeadline,
		StaleThreshold:     cfg.StaleThreshold,
		ManagedCluster:     cfg.ManagedCluster,
		PlatformPreference: cfg.PlatformPreference,
		Certificates:       cfg.CertManager,
		RequestBudget:      budget,
	}
	kernel = reconcile.New(kernelDeps, reconcileCfg)
	deploySvc.SetEnqueuer(kernel)

	// loopCtx is the lifetime of everything that outlives a request: the
	// loops below and deployment completions handed off by the API. It
	// exists before the listener so no handler runs without it. loops
	// tracks the goroutines that run on it, so shutdown can wait for them.
	loopCtx, cancelLoops := context.WithCancel(ctx)
	defer cancelLoops()
	var loops sync.WaitGroup
	deploySvc.SetLifetime(loopCtx)

	// Deployments whose completion the previous daemon was driving when it
	// stopped: they resume on loopCtx, or fail when they cannot, so their
	// runs never stay running and block the environment.
	if resumed, failed, err := deploySvc.RecoverOnBoot(ctx, journalSvc); err != nil {
		return fmt.Errorf("recover deployments: %w", err)
	} else if resumed+failed > 0 {
		slog.InfoContext(ctx, "recovered interrupted deployments", "resumed", resumed, "failed", failed)
	}

	// The backup controller runs beside the kernel and the substrate with
	// its own queue: backup and restore runs are operational work driven by
	// durable backup rows, never by the environment converge loop.
	var backupCtl *backup.Controller
	if kubeClient != nil {
		backupCtl = backup.New(backup.Deps{
			Store:                st,
			Journal:              journalSvc,
			Values:               valueSvc,
			DB:                   dbstore.New(st),
			Deploy:               deploySvc,
			Kube:                 kubeClient,
			Targets:              backupTargets,
			Buckets:              substrateCtl,
			DatabaseBackupSecret: substrateCtl.DatabaseBackupSecret,
			Enqueue:              func(environmentID uuid.UUID) { kernel.EnqueueFor(environmentID, reconcile.ReasonBackup) },
			StatusChanged:        observed.Invalidate,
			Version:              versionpkg.Version,
		}, backup.Config{
			WorkerImage:     cfg.BackupWorkerImage,
			JobTimeout:      cfg.BackupJobTimeout,
			CopyConcurrency: cfg.BackupCopyConcurrency,
			CopyTimeout:     cfg.BackupCopyTimeout,
		})
		if err := backupCtl.RecoverOnBoot(ctx); err != nil {
			return fmt.Errorf("recover backups: %w", err)
		}
	}
	// Credential rotations are journaled runs of their own: the substrate
	// commits and converges the keypair, the controller explains it and
	// waits for the consumers to roll.
	var rotationCtl *rotation.Controller
	if kubeClient != nil && substrateCtl != nil {
		rotationCtl = rotation.New(rotation.Deps{
			Store:     st,
			Journal:   journalSvc,
			DB:        dbstore.New(st),
			Revisions: deploySvc,
			Buckets:   substrateCtl,
			Databases: substrateCtl,
			Status:    kernel.Status,
		}, rotation.Config{})
		if err := rotationCtl.RecoverOnBoot(ctx); err != nil {
			return fmt.Errorf("recover rotations: %w", err)
		}
	}
	// The scheduler turns environment backup schedules into backup runs.
	// It stays quiet without a configured target, so the local dev
	// platform runs it too.
	var backupScheduler *backup.Scheduler
	if backupCtl != nil && cfg.BackupScheduler {
		backupScheduler = backup.NewScheduler(backupCtl)
	}

	// Platform updates: the scan runs wherever a feed is configured; the
	// cluster bridge exists only with a cluster, and reports unmanaged on
	// the dev platform and legacy installs, where the CLI still upgrades.
	updatesSvc := &updates.Service{Store: st, Version: versionpkg.Version, ReleaseBase: cfg.ReleaseBase}
	if cfg.UpdateScan && cfg.UpdateFeedURL != "" {
		updatesSvc.Feed = &updates.GitHubFeed{URL: cfg.UpdateFeedURL}
	}
	if kubeClient != nil {
		updatesSvc.Cluster = &updates.Cluster{Client: kubeClient.Clientset}
	}

	runtimeLogs := &runtimelogs.Streamer{Observed: observed, Store: st}
	// Reads work in API-only mode; only the sampler needs a cluster.
	metricsSvc := &metrics.Service{Store: st}
	// Exec needs the full kube client (the rest.Config drives the exec
	// subresource transport); a nil client answers node_unreachable.
	execSvc := &podexec.Service{Kube: kubeClient, Observed: observed, Store: st}
	// SQL sessions start their client pod through the same client; a nil
	// one answers node_unreachable.
	sqlSvc := &sqlsession.Service{Kube: kubeClient, Store: st, Databases: dbstore.New(st), ManagedCluster: cfg.ManagedCluster}
	// The sanctioned request-time Secret read behind credential reveal.
	var secretReader func(ctx context.Context, namespace, name string) (map[string][]byte, error)
	if kubeClient != nil {
		runtimeLogs.Clientset = kubeClient.Clientset
		sqlSvc.RunnerImage = func(ctx context.Context) (string, error) {
			return bundle.SkalidImage(ctx, kubeClient.Clientset, cfg.BackupWorkerImage)
		}
		secretReader = func(ctx context.Context, namespace, name string) (map[string][]byte, error) {
			secret, err := kubeClient.Clientset.CoreV1().Secrets(namespace).Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				return nil, err
			}
			return secret.Data, nil
		}
	}
	prefixes, err := proxytrust.Parse(cfg.TrustedProxies)
	if err != nil {
		return err
	}
	trustedProxies := proxytrust.New(prefixes)
	proxyCtx, cancelProxies := context.WithCancel(ctx)
	defer cancelProxies()
	if kubeClient != nil {
		go trustedProxies.Run(proxyCtx, kubeClient.Clientset)
	}
	// A typed nil would satisfy the interface; only a live controller sizes
	// pools.
	var poolTuner api.PoolTuner
	var objectStorage api.ObjectStorage
	if substrateCtl != nil {
		poolTuner = substrateCtl
		objectStorage = substrateCtl
	}
	// Every request context derives from requestCtx, which shutdown cancels
	// after requestGrace.
	requestCtx, cancelRequests := context.WithCancel(context.Background())
	defer cancelRequests()
	srv := &http.Server{
		Addr:        cfg.HTTPAddr,
		BaseContext: func(net.Listener) context.Context { return requestCtx },
		Handler: studio.Handler(api.StripAPIPrefix(api.NewRouter(api.Deps{
			Auth:               authSvc,
			CookieSecure:       cfg.CookieSecure,
			TrustProxy:         trustedProxies.Contains,
			Store:              st,
			DB:                 pool,
			Projects:           projectSvc,
			Values:             valueSvc,
			Deploy:             deploySvc,
			Artifacts:          artifactSvc,
			Builds:             buildSvc,
			Journal:            journalSvc,
			Reconcile:          kernel,
			Feed:               projectFeed,
			Registry:           registryClient,
			RegistryToken:      tokenSigner,
			RegistryNodeSecret: cfg.RegistryNodeSecret,
			RuntimeLogs:        runtimeLogs,
			Exec:               execSvc,
			SQL:                sqlSvc,
			Capabilities:       cfg.Capabilities,
			DevCACert:          cfg.DevCACert,
			ManagedCluster:     cfg.ManagedCluster,
			Databases:          dbstore.New(st),
			Pools:              poolTuner,
			ObjectStorage:      objectStorage,
			SecretReader:       secretReader,
			Version:            versionpkg.Version,
			InstanceName:       cfg.InstanceName,
			InstanceID:         instanceID.String(),
			BackupTargets:      backupTargets,
			Backups:            backupCtl,
			Rotation:           rotationCtl,
			Metrics:            metricsSvc,
			Updates:            updatesSvc,
		}))),
		ReadHeaderTimeout: 5 * time.Second,
	}
	serveErr := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErr <- err
		}
	}()

	loops.Go(func() { sweepLoop(loopCtx, authSvc) })

	// The reconciliation kernel: observation sync, workers, and audits. In
	// API-only mode it parks until shutdown.
	loops.Go(func() {
		if err := kernel.Run(loopCtx); err != nil && !errors.Is(err, context.Canceled) {
			slog.Error("reconcile kernel stopped", "err", err)
		}
	})
	if backupCtl != nil {
		loops.Go(func() { backupCtl.Run(loopCtx) })
	}
	if rotationCtl != nil {
		loops.Go(func() { rotationCtl.Run(loopCtx) })
	}
	if backupScheduler != nil {
		loops.Go(func() { backupScheduler.Run(loopCtx) })
	}
	if substrateCtl != nil {
		loops.Go(func() { substrateCtl.Run(loopCtx) })
		// The SeaweedFS provider observer : poll-based, its
		// own named source, so a seaweed outage degrades bucket health
		// without touching cluster observation.
		seaweedPoll := observe.NewPollSource(observed, substrateCtl.SeaweedProbe(), observe.PollOptions{
			Source:  seaweed.SourceName,
			Enqueue: func(environmentID uuid.UUID) { kernel.EnqueueFor(environmentID, reconcile.ReasonPoll) },
		})
		substrateCtl.SetProbePoke(seaweedPoll.Poke)
		loops.Go(func() {
			if err := seaweedPoll.Run(loopCtx); err != nil && !errors.Is(err, context.Canceled) {
				slog.Error("seaweed observer stopped", "err", err)
			}
		})
		// The pool connection observer: a fresh ordinary login per pool
		// each interval, so a pool that refuses new application
		// connections turns its databases unhealthy while its instances
		// still look ready.
		connectionPoll := observe.NewPollSource(observed, substrateCtl.ConnectionProbe(), observe.PollOptions{
			Source:         module.SourceDatabaseConnections,
			Interval:       substrate.ConnectionCheckInterval,
			StaleThreshold: substrate.ConnectionCheckStale,
			Timeout:        substrate.ConnectionCheckTimeout,
			Enqueue:        func(environmentID uuid.UUID) { kernel.EnqueueFor(environmentID, reconcile.ReasonPoll) },
		})
		loops.Go(func() {
			if err := connectionPoll.Run(loopCtx); err != nil && !errors.Is(err, context.Canceled) {
				slog.Error("pool connection observer stopped", "err", err)
			}
		})
	}

	// Staged values and pending artifact records are normally closed
	// explicitly; the sweeps are the safety net for abandoned candidates
	// and dead executors. Run at boot and hourly.
	if _, err := valueSvc.SweepStaged(ctx, 24*time.Hour); err != nil {
		slog.WarnContext(ctx, "sweep staged values", "err", err)
	}
	if _, err := artifactSvc.SweepPending(ctx, 24*time.Hour); err != nil {
		slog.WarnContext(ctx, "sweep pending artifacts", "err", err)
	}
	loops.Go(func() {
		productSweepLoop(loopCtx, valueSvc, artifactSvc, deploySvc, journalSvc, cfg.BuildStaleTimeout)
	})

	// Usage telemetry: samples metrics-server readings into the platform
	// database and prunes them by age. Absent in API-only mode.
	if kubeClient != nil {
		sampler := &metrics.Sampler{
			Store: st, Kube: kubeClient,
			// A second read-only seaweed client is safe: the storage
			// collectors only read the master's volume listing.
			DB:                dbstore.New(st),
			Seaweed:           seaweed.NewClient(kubeClient, substrate.Namespace),
			PlatformNamespace: substrate.Namespace,
		}
		loops.Go(func() { sampler.Run(loopCtx) })
	}

	// The daily release scan (and automatic updates when enabled).
	loops.Go(func() { updatesSvc.Run(loopCtx) })

	slog.InfoContext(ctx, "starting", "service", serviceName, "http_addr", cfg.HTTPAddr)

	sigCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	select {
	case err := <-serveErr:
		return err
	case <-sigCtx.Done():
	}
	slog.Info("shutdown signal received", "service", serviceName)
	return shutdown(srv, cancelRequests, deploySvc, cancelLoops, &loops)
}

// shutdown stops the daemon in two bounded phases, so the next daemon
// never boots beside work this one still drives. First it stops accepting:
// the HTTP server closes its listener and finishes in-flight requests, and
// deployment completions refuse new work while the running ones reach
// their end. Then the loops are cancelled and awaited. A completion still
// running at the drain deadline stops where the cancellation reaches it,
// with nothing failed or discarded, and the next boot resumes it; loop
// work the deadline cuts short is recovered by the journal and the
// reconcilers like a crash.
func shutdown(srv *http.Server, cancelRequests context.CancelFunc, deploySvc *deploy.Service,
	cancelLoops context.CancelFunc, loops *sync.WaitGroup) error {
	drainCtx, cancelDrain := context.WithTimeout(context.Background(), drainTimeout)
	defer cancelDrain()
	served := make(chan error, 1)
	go func() { served <- srv.Shutdown(drainCtx) }()
	grace := time.AfterFunc(requestGrace, cancelRequests)
	defer grace.Stop()
	if err := deploySvc.Drain(drainCtx); err != nil {
		slog.Warn("deployment completions still running at the drain deadline; the next boot resumes them",
			"service", serviceName)
	}
	serveErr := <-served

	cancelLoops()
	stopCtx, cancelStop := context.WithTimeout(context.Background(), stopTimeout)
	defer cancelStop()
	stopped := make(chan struct{})
	go func() {
		loops.Wait()
		close(stopped)
	}()
	if err := deploySvc.Drain(stopCtx); err != nil {
		slog.Warn("deployment completions did not stop in time", "service", serviceName)
	}
	select {
	case <-stopped:
	case <-stopCtx.Done():
		slog.Warn("background loops did not stop in time", "service", serviceName)
	}
	slog.Info("shutdown complete", "service", serviceName)
	return serveErr
}

// sweepLoop hourly clears expired sessions and login challenges.
func sweepLoop(ctx context.Context, svc *auth.Service) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := svc.SweepExpired(ctx); err != nil {
				slog.WarnContext(ctx, "sweep expired auth rows", "err", err)
			}
		}
	}
}

// staleDeploymentSweep is how often abandoned artifact windows are looked
// for. It is the recovery backstop for a client that vanished mid-build,
// not the cleanup path: a window is failed within this interval of passing
// the stale timeout, so the environment it holds frees up minutes after,
// not up to an hour after.
const staleDeploymentSweep = 5 * time.Minute

// productSweepLoop hourly clears staged values and pending artifacts that
// nothing will use, and fails abandoned artifact windows on their own,
// shorter cadence.
func productSweepLoop(ctx context.Context, valueSvc *valuestore.Service, artifactSvc *artifactstore.Service,
	deploySvc *deploy.Service, journalSvc *journal.Service, buildStaleTimeout time.Duration) {
	hourly := time.NewTicker(time.Hour)
	defer hourly.Stop()
	deployments := time.NewTicker(staleDeploymentSweep)
	defer deployments.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-hourly.C:
			if _, err := valueSvc.SweepStaged(ctx, 24*time.Hour); err != nil {
				slog.WarnContext(ctx, "sweep staged values", "err", err)
			}
			if _, err := artifactSvc.SweepPending(ctx, 24*time.Hour); err != nil {
				slog.WarnContext(ctx, "sweep pending artifacts", "err", err)
			}
		case <-deployments.C:
			// Abandoned artifact windows: the client stopped building or
			// verifying; fail the deployment and free the environment.
			if swept, err := deploySvc.SweepStaleDeployments(ctx, journalSvc, buildStaleTimeout); err != nil {
				slog.WarnContext(ctx, "sweep stale deployments", "err", err)
			} else if swept > 0 {
				slog.InfoContext(ctx, "swept stale deployments", "count", swept)
			}
		}
	}
}

func shutdownWithin(fn func(context.Context) error, d time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	if err := fn(ctx); err != nil {
		slog.Error("shutdown", "service", serviceName, "err", err)
	}
}

// selfProbe checks once at boot that the platform domain reaches this edge
// from inside the cluster. It is a diagnostic, not a gate: a cluster that
// cannot hairpin to its own public address would read every route domain
// as unreachable and defer every certificate, and cert-manager's own HTTP-01
// self check would fail on it just the same, so the warning names the
// cause before the first tenant deploy runs into it.
func selfProbe(ctx context.Context, prober *edgeprobe.Prober, reservedHosts []string) {
	if len(reservedHosts) == 0 || reservedHosts[0] == "" {
		return
	}
	// The edge needs a moment after a fresh install; one short wait keeps
	// the boot log free of a spurious warning.
	select {
	case <-ctx.Done():
		return
	case <-time.After(30 * time.Second):
	}
	result := prober.Probe(ctx, reservedHosts[0])
	if result.State == edgeprobe.StateReachable {
		slog.Info("edge self-probe: the platform domain reaches this installation", "domain", result.Domain)
		return
	}
	slog.Warn("edge self-probe: the platform domain does not reach this installation from inside the cluster; route domains will read as unreachable and their certificates will be deferred",
		"domain", result.Domain, "state", string(result.State), "detail", result.Message)
}
