/*
Copyright 2025 The KCP Authors.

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

package syncmanager

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.uber.org/zap"

	controllersync "github.com/kcp-dev/api-syncagent/internal/controller/sync"
	"github.com/kcp-dev/api-syncagent/internal/controllerutil/predicate"
	"github.com/kcp-dev/api-syncagent/internal/discovery"
	"github.com/kcp-dev/api-syncagent/internal/kcp"
	"github.com/kcp-dev/api-syncagent/internal/projection"
	syncagentv1alpha1 "github.com/kcp-dev/api-syncagent/sdk/apis/syncagent/v1alpha1"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	ctrlruntimeclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
	mcmanager "sigs.k8s.io/multicluster-runtime/pkg/manager"
)

const (
	ControllerName = "syncagent-syncmanager"

	syncControllerMinRetryDelay = 5 * time.Second
	syncControllerMaxRetryDelay = 5 * time.Minute
)

type ClusterProviderFunc func() []string

type Reconciler struct {
	// choose to break good practice of never storing a context in a struct,
	// and instead opt to use the app's root context for the dynamically
	// started clusters, so when the Sync Agent shuts down, their shutdown is
	// also triggered.
	ctx context.Context

	localManager          manager.Manager
	dmcm                  *kcp.DynamicMultiClusterManager
	log                   *zap.SugaredLogger
	discoveryClient       *discovery.Client
	resourceProber        *discovery.ResourceProber
	prFilter              labels.Selector
	stateNamespace        string
	agentName             string
	enableServerSideApply bool
	cacheSyncTimeout      time.Duration
	// numSyncWorkers is the number of concurrent workers within each sync controller.
	numSyncWorkers int

	controllerEvents chan event.TypedGenericEvent[*syncagentv1alpha1.PublishedResource]
	// A map of sync controllers, one for each PublishedResource. Each controller
	// remembers the UID and resourceVersion of the PublishedResource it was
	// created for, so that when a PR changes, its old controller is replaced.
	// Only accessed by the reconcile worker, so no lock is needed.
	syncControllers map[types.NamespacedName]*syncController
}

// Add creates a new controller and adds it to the given manager.
func Add(
	ctx context.Context,
	localManager manager.Manager,
	resourceProber *discovery.ResourceProber,
	dmcm *kcp.DynamicMultiClusterManager,
	log *zap.SugaredLogger,
	prFilter labels.Selector,
	stateNamespace string,
	agentName string,
	enableServerSideApply bool,
	numSyncWorkers int,
	cacheSyncTimeout time.Duration,
) error {
	discoveryClient, err := discovery.NewClient(localManager.GetConfig())
	if err != nil {
		return fmt.Errorf("failed to create discovery client: %w", err)
	}

	reconciler := &Reconciler{
		ctx:                   ctx,
		localManager:          localManager,
		dmcm:                  dmcm,
		log:                   log,
		discoveryClient:       discoveryClient,
		prFilter:              prFilter,
		stateNamespace:        stateNamespace,
		agentName:             agentName,
		resourceProber:        resourceProber,
		enableServerSideApply: enableServerSideApply,
		numSyncWorkers:        numSyncWorkers,
		cacheSyncTimeout:      cacheSyncTimeout,
		controllerEvents:      make(chan event.TypedGenericEvent[*syncagentv1alpha1.PublishedResource]),
		syncControllers:       map[types.NamespacedName]*syncController{},
	}

	bldr := builder.
		ControllerManagedBy(localManager).
		Named(ControllerName).
		Watches(
			&syncagentv1alpha1.PublishedResource{},
			&handler.TypedEnqueueRequestForObject[ctrlruntimeclient.Object]{},
			builder.WithPredicates(predicate.ByLabels(prFilter)),
		)

	bldr.WatchesRawSource(source.Channel(reconciler.controllerEvents,
		&handler.TypedEnqueueRequestForObject[*syncagentv1alpha1.PublishedResource]{},
	))
	_, err = bldr.Build(reconciler)

	return err
}

func (r *Reconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	log := r.log.Named(ControllerName)
	log.With("request", req.Name).Debug("Processing")

	pubRes := &syncagentv1alpha1.PublishedResource{}
	if err := r.localManager.GetClient().Get(ctx, req.NamespacedName, pubRes); err != nil {
		if apierrors.IsNotFound(err) {
			// PublishedResources have no finalizer, so a deleted one is only noticed here.
			return reconcile.Result{}, r.cleanupController(log, req.NamespacedName)
		}

		return reconcile.Result{}, err
	}

	var (
		err    error
		result reconcile.Result
	)

	if pubRes.DeletionTimestamp != nil || pubRes.Status.ResourceSchemaName == "" || !isSyncEnabled(pubRes) || !r.prFilter.Matches(labels.Set(pubRes.Labels)) {
		// For PubRes that have not yet been processed, have their sync disabled, are in
		// deletion or no longer match the selector, we cleanup and stop any potentially
		// running sync controller.
		err = r.cleanupController(log, req.NamespacedName)
	} else {
		// Otherwise, ensure a sync controller is running.
		result, err = r.ensureSyncController(ctx, log, pubRes)
	}

	return result, err
}

func (r *Reconciler) ensureSyncController(ctx context.Context, log *zap.SugaredLogger, pubRes *syncagentv1alpha1.PublishedResource) (reconcile.Result, error) {
	key := getPublishedResourceKey(pubRes)
	name := ctrlruntimeclient.ObjectKeyFromObject(pubRes)

	if r.ctx.Err() != nil {
		return reconcile.Result{}, nil
	}

	retryDelay := syncControllerMinRetryDelay

	// Stopped controllers are only removed here, so a late exit can't remove a replacement.
	if controller, exists := r.syncControllers[name]; exists {
		select {
		case <-controller.done:
			// Only the same version backs off; a controller that stopped for an older
			// version is replaced right away.
			if controller.key == key {
				if delay := time.Until(controller.finishedAt.Add(controller.retryDelay)); delay > 0 {
					return reconcile.Result{RequeueAfter: delay}, nil
				}
				retryDelay = nextRetryDelay(controller)
			}
			delete(r.syncControllers, name)
		default:
			// An outdated controller keeps running until its successor has started.
			if controller.key == key {
				return reconcile.Result{}, nil
			}
		}
	}

	prlog := log.With("prkey", key, "name", pubRes.Name)

	// Multicluster-runtime *hates* it when you create a controller that watches
	// a resource that doesn't exist yet. So before we can proceed, we need to make
	// sure the synced resource is available (there is no good condition to
	// check anywhere, so a deep service discovery is required).
	resourceBound, err := r.checkResourceIsBoundEverywhere(ctx, log, pubRes)
	if err != nil {
		return reconcile.Result{}, fmt.Errorf("failed to probe for existence of resource in virtual workspace: %w", err)
	}

	if !resourceBound {
		prlog.Info("Not all required resources are yet available, re-trying controller creation in a moment")
		// TODO: Or return an error to have it exponentially back off?
		return reconcile.Result{RequeueAfter: 1 * time.Second}, nil
	}

	// Use the global app context so this provider is independent of the reconcile
	// context, which might get cancelled right after Reconcile() is done.
	ctrlCtx, ctrlCancel := context.WithCancelCause(r.ctx)

	prlog.Info("Creating new sync controller…")

	// create the sync controller;
	// use the reconciler's log without any additional reconciling context
	runnable, err := controllersync.Create(
		// This can be the reconciling context, as it's only used to find the target CRD during setup;
		// this context *must not* be stored in the sync controller!
		ctx,
		r.localManager,
		r.dmcm.GetManager(),
		pubRes,
		r.discoveryClient,
		r.stateNamespace,
		r.agentName,
		r.enableServerSideApply,
		r.cacheSyncTimeout,
		r.log,
		r.numSyncWorkers,
	)
	if err != nil {
		ctrlCancel(errors.New("failed to create sync controller"))
		return reconcile.Result{}, fmt.Errorf("failed to create sync controller: %w", err)
	}

	controller := &syncController{
		Runnable:   runnable,
		key:        key,
		cancel:     ctrlCancel,
		done:       make(chan struct{}),
		retryDelay: retryDelay,
		notify: func() {
			select {
			case r.controllerEvents <- event.TypedGenericEvent[*syncagentv1alpha1.PublishedResource]{Object: pubRes.DeepCopy()}:
			case <-ctrlCtx.Done():
			}
		},
	}

	// time to start the controller; this will spawn a new goroutine if
	// successful; the new controller will be pre-seeded with all knonwn
	// (engaged) clusters by the DMCM.
	err = r.startAndRecord(log, name, controller, func() error {
		return r.dmcm.StartController(ctrlCtx, log.With("prkey", key), controller)
	})

	return reconcile.Result{}, err
}

// startAndRecord starts a controller and only records it if the start succeeded. An
// outdated controller for the same PublishedResource is replaced only then, so a failed
// start does not leave the PublishedResource without a controller.
func (r *Reconciler) startAndRecord(log *zap.SugaredLogger, name types.NamespacedName, controller *syncController, start func() error) error {
	if err := start(); err != nil {
		controller.cancel(errors.New("failed to start sync controller"))
		return fmt.Errorf("failed to start sync controller: %w", err)
	}

	r.recordController(log, name, controller)

	return nil
}

// recordController remembers the controller for the given PublishedResource. A controller
// that is still running for an older version of the same PublishedResource is stopped, so
// that only one sync controller per PublishedResource is active.
func (r *Reconciler) recordController(log *zap.SugaredLogger, name types.NamespacedName, controller *syncController) {
	if outdated, ok := r.syncControllers[name]; ok {
		log.Infow("Stopping outdated sync controller…", "prkey", outdated.key, "name", name.Name)
		outdated.cancel(errors.New("PublishedResource has changed"))
	}

	r.syncControllers[name] = controller
}

func (r *Reconciler) cleanupController(log *zap.SugaredLogger, name types.NamespacedName) error {
	controller, ok := r.syncControllers[name]
	if ok {
		log.Infow("Stopping sync controller…", "prkey", controller.key, "name", name.Name)
		controller.cancel(errors.New("controller is no longer needed"))
		delete(r.syncControllers, name)
	}

	return nil
}

func (r *Reconciler) checkResourceIsBoundEverywhere(ctx context.Context, log *zap.SugaredLogger, pubRes *syncagentv1alpha1.PublishedResource) (bool, error) {
	projectedGVK, err := projection.ProjectPublishedResourceGVK(ctx, r.discoveryClient, pubRes)
	if err != nil {
		return false, fmt.Errorf("failed to determine projected primary GVK: %w", err)
	}

	return r.resourceProber.HasGVK(ctx, projectedGVK)

	// TODO: If the syncagent ever watches related resources, it also needs to check their GVRs here.
}

func getPublishedResourceKey(pr *syncagentv1alpha1.PublishedResource) string {
	return fmt.Sprintf("%s-%s", pr.UID, pr.ResourceVersion)
}

func isSyncEnabled(pr *syncagentv1alpha1.PublishedResource) bool {
	return pr.Spec.Synchronization == nil || pr.Spec.Synchronization.Enabled
}

// syncController requests a reconcile when the wrapped controller exits unexpectedly.
type syncController struct {
	mcmanager.Runnable
	// key is the UID and resourceVersion of the PublishedResource the controller was created for.
	key        string
	cancel     context.CancelCauseFunc
	done       chan struct{}
	notify     func()
	retryDelay time.Duration
	startedAt  time.Time
	finishedAt time.Time
}

func (c *syncController) Start(ctx context.Context) error {
	c.startedAt = time.Now()
	err := c.Runnable.Start(ctx)
	c.finishedAt = time.Now()
	close(c.done)
	defer c.cancel(errors.New("sync controller stopped"))
	if ctx.Err() == nil {
		c.notify()
	}
	return err
}

// nextRetryDelay doubles the delay for controllers that keep failing and resets
// it once a controller has been running for longer than the maximum delay.
func nextRetryDelay(c *syncController) time.Duration {
	if c.finishedAt.Sub(c.startedAt) >= syncControllerMaxRetryDelay {
		return syncControllerMinRetryDelay
	}
	return min(c.retryDelay*2, syncControllerMaxRetryDelay)
}
