/*
Copyright 2026 The KCP Authors.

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
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/kcp-dev/api-syncagent/internal/discovery"
	"github.com/kcp-dev/api-syncagent/internal/kcp"
	syncagentv1alpha1 "github.com/kcp-dev/api-syncagent/sdk/apis/syncagent/v1alpha1"

	kcpapisv1alpha1 "github.com/kcp-dev/sdk/apis/apis/v1alpha1"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	ctrlruntimeclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	mcmanager "sigs.k8s.io/multicluster-runtime/pkg/manager"
)

type testManager struct {
	manager.Manager
	c     ctrlruntimeclient.Client
	cache cache.Cache
}

func (m testManager) GetAPIReader() ctrlruntimeclient.Reader { return m.c }

func (m testManager) GetClient() ctrlruntimeclient.Client { return m.c }
func (m testManager) GetCache() cache.Cache               { return m.cache }

type testCache struct {
	cache.Cache
	calls   atomic.Int32
	added   atomic.Int32
	removed atomic.Int32
}

func (c *testCache) GetInformer(context.Context, ctrlruntimeclient.Object, ...cache.InformerGetOption) (cache.Informer, error) {
	c.calls.Add(1)
	return testInformer{fail: c.calls.Load() == 1, added: &c.added, removed: &c.removed}, nil
}

type testInformer struct {
	cache.Informer
	fail    bool
	added   *atomic.Int32
	removed *atomic.Int32
}

func (c *testCache) WaitForCacheSync(context.Context) bool { return true }

type syncedRegistration struct {
	toolscache.ResourceEventHandlerRegistration
}

func (syncedRegistration) HasSynced() bool { return true }

func (i testInformer) AddEventHandlerWithOptions(toolscache.ResourceEventHandler, toolscache.HandlerOptions) (toolscache.ResourceEventHandlerRegistration, error) {
	if i.fail {
		return nil, errors.New("injected source startup failure")
	}
	i.added.Add(1)
	return syncedRegistration{}, nil
}

func (i testInformer) RemoveEventHandler(toolscache.ResourceEventHandlerRegistration) error {
	i.removed.Add(1)
	return nil
}

func newDiscoveryServer(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var body string
		switch r.URL.Path {
		case "/api":
			body = `{"kind":"APIVersions","apiVersion":"v1","versions":[]}`
		case "/apis":
			body = `{"kind":"APIGroupList","apiVersion":"v1","groups":[{"name":"apis.kcp.io","versions":[{"groupVersion":"apis.kcp.io/v1alpha1","version":"v1alpha1"}],"preferredVersion":{"groupVersion":"apis.kcp.io/v1alpha1","version":"v1alpha1"}},{"name":"repro.example","versions":[{"groupVersion":"repro.example/v1","version":"v1"}],"preferredVersion":{"groupVersion":"repro.example/v1","version":"v1"}}]}`
		case "/apis/apis.kcp.io/v1alpha1":
			body = `{"kind":"APIResourceList","apiVersion":"v1","groupVersion":"apis.kcp.io/v1alpha1","resources":[{"name":"apiexportendpointslices","kind":"APIExportEndpointSlice","namespaced":false,"verbs":["get","list","watch"]}]}`
		case "/apis/repro.example/v1":
			body = `{"kind":"APIResourceList","apiVersion":"v1","groupVersion":"repro.example/v1","resources":[{"name":"widgets","kind":"Widget","namespaced":true,"verbs":["get","list","watch"]}]}`
		case "/apis/apiextensions.k8s.io/v1/customresourcedefinitions/widgets.repro.example":
			body = `{"kind":"CustomResourceDefinition","apiVersion":"apiextensions.k8s.io/v1","metadata":{"name":"widgets.repro.example"},"spec":{"group":"repro.example","names":{"kind":"Widget","plural":"widgets"},"scope":"Namespaced","versions":[{"name":"v1","served":true,"storage":true}]}}`
		default:
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return server
}

func TestSyncControllerRecovery(t *testing.T) {
	server := newDiscoveryServer(t)
	cfg := &rest.Config{Host: server.URL}
	disc, err := discovery.NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	dmcm, err := kcp.NewDynamicMultiClusterManager(cfg, "test")
	if err != nil {
		t.Fatal(err)
	}
	scheme := runtime.NewScheme()
	if err := kcpapisv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	local := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&kcpapisv1alpha1.APIExportEndpointSlice{ObjectMeta: metav1.ObjectMeta{Name: "test"}}).Build()
	pr := &syncagentv1alpha1.PublishedResource{}
	if err := json.Unmarshal([]byte(`{"metadata":{"name":"widgets","uid":"test-uid","resourceVersion":"1"},"spec":{"resource":{"apiGroup":"repro.example","kind":"Widget","versions":["v1"]}}}`), pr); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c := &testCache{}
	core, logs := observer.New(zap.DebugLevel)
	log := zap.New(core).Sugar()
	r := &Reconciler{
		ctx:              ctx,
		localManager:     testManager{c: local, cache: c},
		dmcm:             dmcm,
		log:              log,
		discoveryClient:  disc,
		resourceProber:   discovery.NewResourceProber(cfg, local, "test"),
		syncControllers:  map[types.NamespacedName]*syncController{},
		controllerEvents: make(chan event.TypedGenericEvent[*syncagentv1alpha1.PublishedResource], 1),
	}
	result, err := r.ensureSyncController(ctx, log, pr)
	if err != nil || !result.IsZero() {
		t.Fatalf("initial create: %v %v", result, err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for logs.FilterMessage("Removing controller").Len() == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("controller did not fail: %+v", logs.All())
		}
		time.Sleep(time.Millisecond)
	}
	if logs.FilterMessage("Controller failed to start").Len() != 1 {
		t.Fatalf("missing failure: %+v", logs.All())
	}

	select {
	case e := <-r.controllerEvents:
		if e.Object.Name != pr.Name {
			t.Fatalf("unexpected event: %v", e.Object.Name)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("failed controller did not request reconciliation")
	}
	result, err = r.ensureSyncController(ctx, log, pr)
	if err != nil || result.RequeueAfter <= 0 {
		t.Fatalf("expected delayed retry, got %v, %v", result, err)
	}
	// The retry must work for exactly the same UID and resourceVersion.
	select {
	case <-time.After(result.RequeueAfter):
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if _, err = r.ensureSyncController(ctx, log, pr); err != nil {
		t.Fatal(err)
	}
	if logs.FilterMessage("Creating new sync controller…").Len() != 2 {
		t.Fatal("unchanged PublishedResource did not recreate failed controller")
	}
	deadline = time.Now().Add(5 * time.Second)
	for logs.FilterMessage("Starting workers").Len() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("replacement did not start workers")
		}
		time.Sleep(time.Millisecond)
	}
	if result, err := r.ensureSyncController(ctx, log, pr); err != nil || !result.IsZero() {
		t.Fatalf("healthy controller: %v %v", result, err)
	}
	if logs.FilterMessage("Creating new sync controller…").Len() != 2 {
		t.Fatal("duplicated healthy controller")
	}
	checkChangedPublishedResource(ctx, t, r, log, logs, pr)
	cancel()
	select {
	case <-r.syncControllers[ctrlruntimeclient.ObjectKeyFromObject(pr)].done:
	case <-time.After(5 * time.Second):
		t.Fatal("replacement did not stop")
	}
	deadline = time.Now().Add(5 * time.Second)
	for c.added.Load() == 0 || c.removed.Load() != c.added.Load() {
		if time.Now().After(deadline) {
			t.Fatalf("expected all %d local event handlers to be removed, got %d", c.added.Load(), c.removed.Load())
		}
		time.Sleep(time.Millisecond)
	}
}

// checkChangedPublishedResource checks that a changed PublishedResource replaces its running
// controller, and that a controller that stopped for an older version is replaced without backoff.
func checkChangedPublishedResource(ctx context.Context, t *testing.T, r *Reconciler, log *zap.SugaredLogger, logs *observer.ObservedLogs, pr *syncagentv1alpha1.PublishedResource) {
	t.Helper()

	name := ctrlruntimeclient.ObjectKeyFromObject(pr)
	outdated := r.syncControllers[name]
	pr = pr.DeepCopy()
	pr.ResourceVersion = "2"
	if result, err := r.ensureSyncController(ctx, log, pr); err != nil || !result.IsZero() {
		t.Fatalf("changed PublishedResource: %v %v", result, err)
	}
	if current := r.syncControllers[name]; current == outdated || current.key != getPublishedResourceKey(pr) {
		t.Fatal("changed PublishedResource did not replace its controller")
	}
	select {
	case <-outdated.done:
	case <-time.After(5 * time.Second):
		t.Fatal("outdated controller did not stop")
	}
	// A controller that stopped for an older version is replaced without backoff.
	stopped := r.syncControllers[name]
	stopped.cancel(errors.New("stopped by test"))
	select {
	case <-stopped.done:
	case <-time.After(5 * time.Second):
		t.Fatal("controller did not stop")
	}
	pr = pr.DeepCopy()
	pr.ResourceVersion = "3"
	if result, err := r.ensureSyncController(ctx, log, pr); err != nil || !result.IsZero() {
		t.Fatalf("stopped controller of an older version: %v %v", result, err)
	}
	if logs.FilterMessage("Creating new sync controller…").Len() != 4 {
		t.Fatal("stopped controller of an older version was not replaced right away")
	}
}

type testRunnable struct {
	mcmanager.Runnable
	start func(context.Context) error
}

func (r testRunnable) Start(ctx context.Context) error { return r.start(ctx) }

func TestSyncControllerExit(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cancel bool
		err    error
	}{
		{name: "failure", err: errors.New("startup failed")},
		{name: "unexpected clean exit"},
		{name: "shutdown", cancel: true, err: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			notified := false
			c := &syncController{Runnable: testRunnable{start: func(context.Context) error { return tc.err }}, cancel: cancel, done: make(chan struct{}), notify: func() { notified = true }}
			if tc.cancel {
				cancel(errors.New("intentional shutdown"))
			}
			if err := c.Start(ctx); !errors.Is(err, tc.err) {
				t.Fatalf("unexpected error: %v", err)
			}
			if notified == tc.cancel {
				t.Fatalf("notified=%v, intentional cancellation=%v", notified, tc.cancel)
			}
			select {
			case <-c.done:
			default:
				t.Fatal("completion not recorded")
			}
			if ctx.Err() == nil {
				t.Fatal("controller context was not cancelled")
			}
		})
	}
}

func TestCleanupDoesNotRemoveReplacement(t *testing.T) {
	ctx, cancel := context.WithCancelCause(t.Context())
	old := &syncController{Runnable: testRunnable{start: func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }}, cancel: cancel, done: make(chan struct{}), notify: func() { t.Error("intentional cleanup requested retry") }}
	pr := &syncagentv1alpha1.PublishedResource{ObjectMeta: metav1.ObjectMeta{Name: "test", UID: "uid", ResourceVersion: "1"}}
	name := ctrlruntimeclient.ObjectKeyFromObject(pr)
	r := &Reconciler{syncControllers: map[types.NamespacedName]*syncController{name: old}}
	if err := r.cleanupController(zap.NewNop().Sugar(), name); err != nil {
		t.Fatal(err)
	}
	replacement := &syncController{done: make(chan struct{})}
	r.syncControllers[name] = replacement
	if err := old.Start(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if r.syncControllers[name] != replacement {
		t.Fatal("old completion removed replacement")
	}
}

func TestNextRetryDelay(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name    string
		delay   time.Duration
		running time.Duration
		want    time.Duration
	}{
		{name: "doubles", delay: syncControllerMinRetryDelay, want: 2 * syncControllerMinRetryDelay},
		{name: "capped", delay: syncControllerMaxRetryDelay, want: syncControllerMaxRetryDelay},
		{name: "resets after a healthy run", delay: syncControllerMaxRetryDelay, running: syncControllerMaxRetryDelay, want: syncControllerMinRetryDelay},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &syncController{retryDelay: tc.delay, startedAt: now.Add(-tc.running), finishedAt: now}
			if got := nextRetryDelay(c); got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

var testName = types.NamespacedName{Name: "my-pr"}

func newTestReconciler(t *testing.T, objects ...ctrlruntimeclient.Object) *Reconciler {
	t.Helper()

	scheme := runtime.NewScheme()
	if err := syncagentv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("Failed to build scheme: %v", err)
	}

	return &Reconciler{
		ctx:             context.Background(),
		log:             zap.NewNop().Sugar(),
		localManager:    testManager{c: fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()},
		prFilter:        labels.Everything(),
		syncControllers: map[types.NamespacedName]*syncController{},
	}
}

func recordTestController(r *Reconciler, key string) context.Context {
	ctx, cancel := context.WithCancelCause(context.Background())
	r.recordController(r.log, testName, &syncController{key: key, cancel: cancel, done: make(chan struct{})})

	return ctx
}

func TestChangedPublishedResourceReplacesController(t *testing.T) {
	r := newTestReconciler(t)

	oldCtx := recordTestController(r, "uid-1")
	newCtx := recordTestController(r, "uid-2")

	if oldCtx.Err() == nil {
		t.Error("Controller for the old version of the PublishedResource must be stopped.")
	}

	if newCtx.Err() != nil {
		t.Error("Controller for the new version of the PublishedResource must keep running.")
	}

	if current := r.syncControllers[testName]; current.key != "uid-2" {
		t.Errorf("Expected controller for the new version to be recorded, got %q.", current.key)
	}
}

func TestFailedStartKeepsOutdatedController(t *testing.T) {
	r := newTestReconciler(t)

	oldCtx := recordTestController(r, "uid-1")

	newCtx, newCancel := context.WithCancelCause(context.Background())
	failed := &syncController{key: "uid-2", cancel: newCancel, done: make(chan struct{})}
	if err := r.startAndRecord(r.log, testName, failed, func() error { return errors.New("boom") }); err == nil {
		t.Fatal("Expected an error.")
	}

	if oldCtx.Err() != nil {
		t.Error("Controller for the old version must keep running when its successor failed to start.")
	}

	if newCtx.Err() == nil {
		t.Error("Controller that failed to start must be cancelled.")
	}

	if current := r.syncControllers[testName]; current.key != "uid-1" {
		t.Errorf("Expected the old controller to stay recorded so that the start is retried, got %q.", current.key)
	}

	// the retry succeeds and replaces the old controller
	_, retryCancel := context.WithCancelCause(context.Background())
	retry := &syncController{key: "uid-2", cancel: retryCancel, done: make(chan struct{})}
	if err := r.startAndRecord(r.log, testName, retry, func() error { return nil }); err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}

	if oldCtx.Err() == nil {
		t.Error("Controller for the old version must be stopped once its successor has started.")
	}

	if current := r.syncControllers[testName]; current.key != "uid-2" {
		t.Errorf("Expected controller for the new version to be recorded, got %q.", current.key)
	}
}

func TestDeletedPublishedResourceStopsController(t *testing.T) {
	r := newTestReconciler(t)

	ctx := recordTestController(r, "uid-1")

	if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: testName}); err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}

	if ctx.Err() == nil {
		t.Error("Controller of a deleted PublishedResource must be stopped.")
	}

	if _, exists := r.syncControllers[testName]; exists {
		t.Error("Controller of a deleted PublishedResource must be forgotten.")
	}
}

func TestPublishedResourceInDeletionStopsController(t *testing.T) {
	now := metav1.Now()
	pubRes := &syncagentv1alpha1.PublishedResource{
		ObjectMeta: metav1.ObjectMeta{
			Name:              testName.Name,
			UID:               "uid",
			DeletionTimestamp: &now,
			// the fake client refuses objects with a deletionTimestamp but no finalizers
			Finalizers: []string{"example.com/test"},
		},
		// a processed PublishedResource, so that the deletionTimestamp is the only reason to stop
		Status: syncagentv1alpha1.PublishedResourceStatus{
			ResourceSchemaName: "v1.things.example.com",
		},
	}

	r := newTestReconciler(t, pubRes)

	// the controller was started for an older version, before the deletionTimestamp was set
	ctx := recordTestController(r, "uid-1")

	if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: testName}); err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}

	if ctx.Err() == nil {
		t.Error("Controller of a PublishedResource in deletion must be stopped.")
	}

	if _, exists := r.syncControllers[testName]; exists {
		t.Error("Controller of a PublishedResource in deletion must be forgotten.")
	}
}

func TestPublishedResourceNotMatchingSelectorStopsController(t *testing.T) {
	pubRes := &syncagentv1alpha1.PublishedResource{
		ObjectMeta: metav1.ObjectMeta{
			Name:   testName.Name,
			UID:    "uid",
			Labels: map[string]string{"agent": "other"},
		},
		Status: syncagentv1alpha1.PublishedResourceStatus{
			ResourceSchemaName: "v1.things.example.com",
		},
	}

	r := newTestReconciler(t, pubRes)
	r.prFilter = labels.SelectorFromSet(labels.Set{"agent": "mine"})

	current := &syncagentv1alpha1.PublishedResource{}
	if err := r.localManager.GetClient().Get(context.Background(), testName, current); err != nil {
		t.Fatalf("Failed to get PublishedResource: %v", err)
	}

	// the controller was started for this version, before the selector stopped matching
	ctx := recordTestController(r, getPublishedResourceKey(current))

	if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: testName}); err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}

	if ctx.Err() == nil {
		t.Error("Controller of a PublishedResource that no longer matches the selector must be stopped.")
	}

	if _, exists := r.syncControllers[testName]; exists {
		t.Error("Controller of a PublishedResource that no longer matches the selector must be forgotten.")
	}
}
