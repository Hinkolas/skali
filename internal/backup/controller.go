package backup

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"k8s.io/client-go/util/workqueue"

	"github.com/Hinkolas/skali/internal/dbstore"
	"github.com/Hinkolas/skali/internal/deploy"
	"github.com/Hinkolas/skali/internal/journal"
	"github.com/Hinkolas/skali/internal/kube"
	"github.com/Hinkolas/skali/internal/store"
	"github.com/Hinkolas/skali/internal/substrate"
	"github.com/Hinkolas/skali/internal/valuestore"
)

// Deps are the backup controller's collaborators. The controller runs
// beside the reconcile kernel and the substrate with its own queue: backup
// and restore runs are operational work driven by durable backup rows,
// never by the environment converge loop.
type Deps struct {
	Store   *store.Store
	Journal *journal.Service
	Values  *valuestore.Service
	DB      *dbstore.Service
	Deploy  *deploy.Service
	Kube    *kube.Client
	Targets *TargetStore
	// Buckets is the substrate's bucket door: platform-identity access
	// for backups and restores, and the restore fence. Nil disables bucket
	// components with a visible error.
	Buckets BucketAccess
	// DatabaseBackupSecret waits for the dedicated dump login. Restores
	// only require the target application's credentials.
	DatabaseBackupSecret func(context.Context, store.DatabaseTenant) (string, error)
	// Enqueue pokes the environment reconciler; restore uses it to stop and
	// resume the environment around data movement.
	Enqueue func(environmentID uuid.UUID)
	// StatusChanged tells status streams that the environment's status
	// changed without a cluster change: a restore holding it concluded, or
	// its hold was lifted. Nil when nothing streams status.
	StatusChanged func(environmentID uuid.UUID)
	// Version is stamped into snapshot manifests.
	Version string
}

// BucketAccess is what the backup engine asks of the substrate for one
// service's bucket; *substrate.Controller implements it.
type BucketAccess interface {
	// PlatformBucketAccess resolves the bucket and the platform keypair.
	PlatformBucketAccess(ctx context.Context, environmentID uuid.UUID, serviceKey string) (substrate.BucketAccess, error)
	// PlatformIdentityReady reports substrate.ErrPlatformIdentityPending
	// while the platform keypair does not exist yet.
	PlatformIdentityReady(ctx context.Context) error
	// FenceBucket keeps the environment's credentials away from the
	// bucket while a restore rewrites it; UnfenceBucket lets them back.
	FenceBucket(ctx context.Context, environmentID uuid.UUID, serviceKey string) error
	UnfenceBucket(ctx context.Context, environmentID uuid.UUID, serviceKey string) error
}

type Config struct {
	Workers int
	// WorkerImage overrides the image backup Jobs run the data mover in;
	// empty resolves the daemon's own Deployment image.
	WorkerImage string
	// JobTimeout bounds one backup or restore Job.
	JobTimeout time.Duration
	// ReconvergeTimeout bounds how long a restore waits for the resumed
	// revision to become healthy before the run fails (the target stays,
	// reconciliation continues).
	ReconvergeTimeout time.Duration
	// CopyConcurrency is how many objects a bucket backup or restore copies
	// at once; zero takes the default.
	CopyConcurrency int
	// CopyTimeout bounds the in-process work of one bucket component (the
	// count, the copy, a restore's clear and check) and a restore's
	// verification of the snapshot: the parts no Job deadline covers.
	CopyTimeout time.Duration
	// CopyStallTimeout abandons one object's copy attempt that moved no
	// data for this long; zero takes the default.
	CopyStallTimeout time.Duration
}

// Controller executes backup and restore rows. Create with New, start with
// Run; CreateBackup and friends are the API-facing entry points.
type Controller struct {
	deps  Deps
	cfg   Config
	queue workqueue.TypedRateLimitingInterface[uuid.UUID]
	// openStore opens a bucket-scoped object store for the target; tests
	// point it at an in-memory fake.
	openStore func(s3Location) (objectStore, error)
	// openBucket opens a service's bucket as the platform identity; tests
	// point it at an in-memory fake.
	openBucket func(ctx context.Context, environmentID uuid.UUID, serviceKey string) (objectStore, string, error)
	// revisions loads revision documents; deps.Deploy in production, a
	// fake in tests.
	revisions revisionLoader
	// resume points a restored environment back at its revision and lifts
	// the restore's hold; deps.Deploy in production, a fake in tests.
	resume func(ctx context.Context, environmentID, revisionID, restoreID uuid.UUID) error

	// manifests remembers the target's manifests for Summarize.
	manifests manifestCache

	// mu guards running.
	mu sync.Mutex
	// running holds the cancel of every row in execution, keyed by its run,
	// so a cancel of the run reaches the work (Cancel).
	running map[uuid.UUID]context.CancelCauseFunc
}

func New(deps Deps, cfg Config) *Controller {
	if cfg.Workers <= 0 {
		// Backups move data; one at a time per installation is deliberate.
		cfg.Workers = 1
	}
	if cfg.JobTimeout <= 0 {
		cfg.JobTimeout = time.Hour
	}
	if cfg.ReconvergeTimeout <= 0 {
		cfg.ReconvergeTimeout = 10 * time.Minute
	}
	if cfg.CopyConcurrency <= 0 {
		cfg.CopyConcurrency = defaultCopyConcurrency
	}
	if cfg.CopyTimeout <= 0 {
		cfg.CopyTimeout = defaultCopyTimeout
	}
	c := &Controller{
		deps: deps,
		cfg:  cfg,
		queue: workqueue.NewTypedRateLimitingQueue(
			workqueue.DefaultTypedControllerRateLimiter[uuid.UUID]()),
		openStore: func(loc s3Location) (objectStore, error) { return newObjectStore(loc) },
		running:   map[uuid.UUID]context.CancelCauseFunc{},
	}
	c.openBucket = c.openServiceBucket
	if deps.Deploy != nil {
		c.revisions = deps.Deploy
		c.resume = deps.Deploy.ResumeRevision
	}
	return c
}

// copyOptions is how bucket copies run under this controller's settings.
func (c *Controller) copyOptions() copyOptions {
	return copyOptions{Concurrency: c.cfg.CopyConcurrency, StallTimeout: c.cfg.CopyStallTimeout}
}

// copyTimeoutError is in-process work that ran into the controller's copy
// timeout.
type copyTimeoutError struct {
	What  string
	Limit time.Duration
}

func (e *copyTimeoutError) Error() string {
	return fmt.Sprintf("%s did not finish within %s (SKALI_BACKUP_COPY_TIMEOUT)", e.What, e.Limit)
}

// withinCopyTimeout runs fn under the copy timeout and reports running
// into it as such, in place of whatever the interrupted call returned. A
// cancel from outside stays a cancel.
func (c *Controller) withinCopyTimeout(ctx context.Context, what string, fn func(context.Context) error) error {
	timeout := &copyTimeoutError{What: what, Limit: c.cfg.CopyTimeout}
	ctx, cancel := context.WithTimeoutCause(ctx, c.cfg.CopyTimeout, timeout)
	defer cancel()
	err := fn(ctx)
	if err != nil && errors.Is(context.Cause(ctx), timeout) {
		return timeout
	}
	return err
}

// Enqueue schedules one backup row's execution.
func (c *Controller) Enqueue(id uuid.UUID) {
	c.queue.Add(id)
}

// Run processes backup work, and sweeps stranded runs, until the context
// ends.
func (c *Controller) Run(ctx context.Context) {
	var wg sync.WaitGroup
	for range c.cfg.Workers {
		wg.Go(func() {
			for c.processNext(ctx) {
			}
		})
	}
	wg.Go(func() {
		ticker := time.NewTicker(sweepInterval)
		defer ticker.Stop()
		for {
			if err := c.sweep(ctx); err != nil && ctx.Err() == nil {
				slog.WarnContext(ctx, "backup: sweep stranded runs", "err", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	})
	<-ctx.Done()
	c.queue.ShutDown()
	wg.Wait()
}

func (c *Controller) processNext(ctx context.Context) bool {
	id, shutdown := c.queue.Get()
	if shutdown {
		return false
	}
	defer c.queue.Done(id)

	start := time.Now()
	if err := c.process(ctx, id); err != nil {
		slog.ErrorContext(ctx, "backup: process", "backup", id, "err", err,
			"elapsed", time.Since(start).Round(time.Millisecond))
	}
	c.queue.Forget(id)
	return true
}
