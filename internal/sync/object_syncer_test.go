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

package sync

import (
	"context"
	"errors"
	"maps"
	"strings"
	"testing"

	"go.uber.org/zap"

	"github.com/kcp-dev/logicalcluster/v3"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/tools/record"
	ctrlruntimeclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// fakeStateStore is a minimal ObjectStateStore for unit tests.
type fakeStateStore struct {
	lastKnown *unstructured.Unstructured
}

func (f *fakeStateStore) Get(_ context.Context, _ syncSide) (*unstructured.Unstructured, error) {
	return f.lastKnown, nil
}

func (f *fakeStateStore) Put(_ context.Context, _ *unstructured.Unstructured, _ logicalcluster.Name, _ []string) error {
	return nil
}

func makeUnstructuredWithStatus(name, namespace string, status map[string]interface{}) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetAPIVersion("test.example.com/v1")
	obj.SetKind("Widget")
	obj.SetName(name)
	obj.SetNamespace(namespace)
	if status != nil {
		if err := unstructured.SetNestedMap(obj.Object, status, "status"); err != nil {
			panic(err)
		}
	}
	return obj
}

func TestHandleDeletionUsesPropagationPolicy(t *testing.T) {
	testcases := []struct {
		name     string
		policy   metav1.DeletionPropagation
		expected metav1.DeletionPropagation
	}{
		{
			name:     "foreground",
			policy:   metav1.DeletePropagationForeground,
			expected: metav1.DeletePropagationForeground,
		},
		{
			name:     "orphan",
			policy:   metav1.DeletePropagationOrphan,
			expected: metav1.DeletePropagationOrphan,
		},
		{
			name:     "background",
			policy:   metav1.DeletePropagationBackground,
			expected: metav1.DeletePropagationBackground,
		},
		{
			name:     "background by default",
			expected: metav1.DeletePropagationBackground,
		},
	}

	for _, testcase := range testcases {
		t.Run(testcase.name, func(t *testing.T) {
			destination := makeUnstructuredWithStatus("destination", "default", nil)

			var got *metav1.DeletionPropagation
			destinationClient := newFakeClientBuilder().
				WithObjects(destination).
				WithInterceptorFuncs(interceptor.Funcs{
					Delete: func(ctx context.Context, client ctrlruntimeclient.WithWatch, obj ctrlruntimeclient.Object, options ...ctrlruntimeclient.DeleteOption) error {
						deleteOptions := &ctrlruntimeclient.DeleteOptions{}
						for _, option := range options {
							option.ApplyToDelete(deleteOptions)
						}
						got = deleteOptions.PropagationPolicy
						return client.Delete(ctx, obj, options...)
					},
				}).
				Build()

			source := makeUnstructuredWithStatus("source", "default", nil)
			source.SetFinalizers([]string{testFinalizer})
			now := metav1.Now()
			source.SetDeletionTimestamp(&now)

			syncer := objectSyncer{
				blockSourceDeletion:       true,
				finalizer:                 testFinalizer,
				deletionPropagationPolicy: testcase.policy,
				eventObjSide:              syncSideSource,
			}
			ctx := WithEventRecorder(t.Context(), record.NewFakeRecorder(1))

			requeue, err := syncer.handleDeletion(ctx, zap.NewNop().Sugar(), syncSide{object: source}, syncSide{
				client: destinationClient,
				object: destination,
			})
			if err != nil {
				t.Fatalf("handleDeletion returned an error: %v", err)
			}
			if !requeue {
				t.Fatal("handleDeletion did not request a requeue")
			}
			if got == nil || *got != testcase.expected {
				t.Fatalf("expected %q propagation policy, got %v", testcase.expected, got)
			}
		})
	}
}

func TestObjectSyncerSyncsStatusBack(t *testing.T) {
	modes := []struct {
		name string
		ssa  bool
	}{
		{name: "client-side merge"},
		{name: "server-side apply", ssa: true},
	}
	testcases := []struct {
		name                 string
		hasStatusSubresource bool
		updateErr            error
		wantPhase            string
		wantEvent            string
	}{
		{
			name:                 "syncs destination status back to source",
			hasStatusSubresource: true,
			wantPhase:            "ready",
			wantEvent:            "Normal ObjectStatusSynced ",
		},
		{
			name:      "warns when source has no status subresource",
			wantPhase: "pending",
			wantEvent: "Warning StatusSubresourceMissing ",
		},
		{
			name:                 "propagates other status update errors",
			hasStatusSubresource: true,
			updateErr:            apierrors.NewServiceUnavailable("status update failed"),
			wantPhase:            "pending",
		},
	}

	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			for _, testcase := range testcases {
				t.Run(testcase.name, func(t *testing.T) {
					source := makeUnstructuredWithStatus("my-widget", "", map[string]interface{}{"phase": "pending"})
					dest := makeUnstructuredWithStatus("my-widget", "", map[string]interface{}{"phase": "ready"})
					sourceClient := buildFakeClient(source)
					if testcase.hasStatusSubresource {
						sourceClient = buildFakeClientWithStatus(source)
					}
					if testcase.updateErr != nil {
						sourceClient = newFakeClientBuilder().WithObjects(source).WithStatusSubresource(source).WithInterceptorFuncs(interceptor.Funcs{
							SubResourceUpdate: func(_ context.Context, _ ctrlruntimeclient.Client, subResourceName string, _ ctrlruntimeclient.Object, _ ...ctrlruntimeclient.SubResourceUpdateOption) error {
								if subResourceName != "status" {
									t.Fatalf("unexpected subresource update: %s", subResourceName)
								}
								return testcase.updateErr
							},
						}).Build()
					}

					lastKnown := source.DeepCopy()
					if err := stripMetadata(lastKnown); err != nil {
						t.Fatalf("failed to prepare last-known state: %v", err)
					}
					syncer := &objectSyncer{
						useServerSideApply: mode.ssa,
						syncStatusBack:     true,
						subresources:       []string{"status"},
						stateStore:         &fakeStateStore{lastKnown: lastKnown},
						destCreator: func(obj *unstructured.Unstructured) (*unstructured.Unstructured, error) {
							return obj.DeepCopy(), nil
						},
					}
					recorder := record.NewFakeRecorder(10)
					ctx := WithEventRecorder(t.Context(), recorder)
					requeue, err := syncer.Sync(ctx, zap.NewNop().Sugar(),
						syncSide{object: source, client: sourceClient},
						syncSide{object: dest, client: buildFakeClientWithStatus(dest)},
					)
					if !errors.Is(err, testcase.updateErr) {
						t.Fatalf("expected error %v, got %v", testcase.updateErr, err)
					}
					if requeue {
						t.Error("status back-sync should not request a requeue")
					}

					// Check the persisted status: the in-memory source is changed even if the update fails.
					got := makeUnstructuredWithStatus("my-widget", "", nil)
					if err := sourceClient.Get(ctx, ctrlruntimeclient.ObjectKeyFromObject(source), got); err != nil {
						t.Fatalf("failed to get source object: %v", err)
					}
					phase, _, err := unstructured.NestedString(got.Object, "status", "phase")
					if err != nil || phase != testcase.wantPhase {
						t.Errorf("expected source status.phase=%q, got %q (error: %v)", testcase.wantPhase, phase, err)
					}

					select {
					case event := <-recorder.Events:
						if testcase.wantEvent == "" || !strings.HasPrefix(event, testcase.wantEvent) {
							t.Errorf("expected event prefix %q, got %q", testcase.wantEvent, event)
						}
					default:
						if testcase.wantEvent != "" {
							t.Errorf("expected event prefix %q, but no event was recorded", testcase.wantEvent)
						}
					}
				})
			}
		})
	}
}

func TestSyncObjectStatusForward(t *testing.T) {
	log := zap.NewNop().Sugar()

	t.Run("no-op when syncStatusForward is false", func(t *testing.T) {
		source := makeUnstructuredWithStatus("src", "default", map[string]interface{}{"phase": "ready"})
		dest := makeUnstructuredWithStatus("dst", "default", nil)
		destClient := buildFakeClientWithStatus(dest)

		syncer := &objectSyncer{syncStatusForward: false}
		ctx := WithEventRecorder(t.Context(), record.NewFakeRecorder(10))

		err := syncer.syncObjectStatusForward(ctx, log, syncSide{object: source}, syncSide{object: dest, client: destClient})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		got := dest.UnstructuredContent()["status"]
		if got != nil {
			t.Errorf("expected dest status to remain nil, got %v", got)
		}
	})

	t.Run("no-op when dest object is nil", func(t *testing.T) {
		source := makeUnstructuredWithStatus("src", "default", map[string]interface{}{"phase": "ready"})

		syncer := &objectSyncer{syncStatusForward: true}
		ctx := WithEventRecorder(t.Context(), record.NewFakeRecorder(10))

		err := syncer.syncObjectStatusForward(ctx, log, syncSide{object: source}, syncSide{object: nil})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("syncs status from source to dest when they differ", func(t *testing.T) {
		source := makeUnstructuredWithStatus("src", "default", map[string]interface{}{"phase": "ready"})
		dest := makeUnstructuredWithStatus("dst", "default", nil)
		destClient := buildFakeClientWithStatus(dest)

		syncer := &objectSyncer{syncStatusForward: true, eventObjSide: syncSideSource}
		ctx := WithEventRecorder(t.Context(), record.NewFakeRecorder(10))

		err := syncer.syncObjectStatusForward(ctx, log, syncSide{object: source}, syncSide{object: dest, client: destClient})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		phase, _, _ := unstructured.NestedString(dest.Object, "status", "phase")
		if phase != "ready" {
			t.Errorf("expected dest status.phase=ready, got %q", phase)
		}
	})

	t.Run("no-op when status is already equal", func(t *testing.T) {
		status := map[string]interface{}{"phase": "ready"}
		source := makeUnstructuredWithStatus("src", "default", status)
		dest := makeUnstructuredWithStatus("dst", "default", status)
		destClient := buildFakeClientWithStatus(dest)

		syncer := &objectSyncer{syncStatusForward: true}
		ctx := WithEventRecorder(t.Context(), record.NewFakeRecorder(10))

		err := syncer.syncObjectStatusForward(ctx, log, syncSide{object: source}, syncSide{object: dest, client: destClient})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("emits warning and returns nil when dest has no status subresource (404)", func(t *testing.T) {
		source := makeUnstructuredWithStatus("src", "default", map[string]interface{}{"phase": "ready"})
		dest := makeUnstructuredWithStatus("dst", "default", nil)

		// Build a client that does NOT register the status subresource, so Status().Update() → 404.
		destClient := buildFakeClient(dest)

		syncer := &objectSyncer{syncStatusForward: true, eventObjSide: syncSideSource}
		recorder := record.NewFakeRecorder(10)
		ctx := WithEventRecorder(t.Context(), recorder)

		err := syncer.syncObjectStatusForward(ctx, log, syncSide{object: source}, syncSide{object: dest, client: destClient})
		if err != nil {
			t.Fatalf("expected no error on 404, got: %v", err)
		}

		select {
		case event := <-recorder.Events:
			if event == "" {
				t.Error("expected a Warning event to be emitted")
			}
		default:
			t.Error("expected a Warning event to be emitted but channel was empty")
		}
	})
}

// TestSyncObjectContentsForwardStatusRunsEvenOnSpecRequeue verifies the key invariant:
// syncObjectStatusForward is called unconditionally in syncObjectContents, even when
// syncObjectSpec already returned requeue=true due to a pending spec change.
// A future refactor that re-introduces an early return after spec sync would silently
// break status sync for simultaneous spec+status changes.
func TestSyncObjectContentsForwardStatusRunsEvenOnSpecRequeue(t *testing.T) {
	log := zap.NewNop().Sugar()

	// Source: new spec + status set.
	source := &unstructured.Unstructured{}
	source.SetAPIVersion("test.example.com/v1")
	source.SetKind("Widget")
	source.SetName("my-widget")
	source.SetNamespace("default")
	if err := unstructured.SetNestedField(source.Object, "new-value", "spec", "username"); err != nil {
		t.Fatal(err)
	}
	if err := unstructured.SetNestedField(source.Object, "ready", "status", "phase"); err != nil {
		t.Fatal(err)
	}

	// Dest: old spec, no status.
	dest := &unstructured.Unstructured{}
	dest.SetAPIVersion("test.example.com/v1")
	dest.SetKind("Widget")
	dest.SetName("my-widget")
	dest.SetNamespace("default")
	if err := unstructured.SetNestedField(dest.Object, "old-value", "spec", "username"); err != nil {
		t.Fatal(err)
	}

	destClient := buildFakeClientWithStatus(dest)

	// Last known source state has old spec — so syncObjectSpec sees a diff and patches, returning requeue=true.
	lastKnown := &unstructured.Unstructured{}
	lastKnown.SetAPIVersion("test.example.com/v1")
	lastKnown.SetKind("Widget")
	lastKnown.SetName("my-widget")
	if err := unstructured.SetNestedField(lastKnown.Object, "old-value", "spec", "username"); err != nil {
		t.Fatal(err)
	}

	syncer := &objectSyncer{
		stateStore:        &fakeStateStore{lastKnown: lastKnown},
		syncStatusForward: true,
		subresources:      []string{"status"},
		destCreator:       func(u *unstructured.Unstructured) (*unstructured.Unstructured, error) { return u.DeepCopy(), nil },
		eventObjSide:      syncSideSource,
	}

	recorder := record.NewFakeRecorder(10)
	ctx := WithEventRecorder(t.Context(), recorder)
	ctx = WithClusterName(ctx, logicalcluster.Name("testcluster"))

	sourceSide := syncSide{object: source, clusterName: "testcluster"}
	destSide := syncSide{object: dest, client: destClient}

	requeue, err := syncer.syncObjectContents(ctx, log, sourceSide, destSide)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !requeue {
		t.Error("expected requeue=true because spec changed, but got false")
	}

	// Even though spec sync returned requeue=true, the dest status must have been updated.
	phase, _, _ := unstructured.NestedString(dest.Object, "status", "phase")
	if phase != "ready" {
		t.Errorf("expected dest status.phase=ready after syncObjectContents, got %q — forward status sync did not run on spec requeue", phase)
	}
}

func TestEnsureDestMetadataPersisted(t *testing.T) {
	log := zap.NewNop().Sugar()

	makeCopy := func() *unstructured.Unstructured {
		obj := &unstructured.Unstructured{}
		obj.SetAPIVersion("test.example.com/v1")
		obj.SetKind("Widget")
		obj.SetName("my-widget")
		obj.SetNamespace("default")
		return obj
	}

	destLabels := map[string]string{
		relatedOwnerLabel:      "testcluster",
		relatedIdentifierLabel: "credentials",
	}
	destAnnotations := map[string]string{
		relatedPrimaryNameAnnotation: "my-primary",
	}

	t.Run("backfills provenance metadata onto a pre-existing copy and is idempotent", func(t *testing.T) {
		// A copy that predates the feature: it exists on the destination but carries none of the
		// provenance labels/annotations the prune relies on.
		dest := makeCopy()
		destClient := buildFakeClient(dest)

		syncer := &objectSyncer{destLabels: destLabels, destAnnotations: destAnnotations}
		destSide := syncSide{object: dest, client: destClient}

		updated, err := syncer.ensureDestMetadataPersisted(t.Context(), log, destSide)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !updated {
			t.Fatal("expected updated=true because the copy was missing the provenance metadata")
		}

		// The change must be persisted to the API, not just to the in-memory object.
		persisted := makeCopy()
		if err := destClient.Get(t.Context(), ctrlruntimeclient.ObjectKeyFromObject(dest), persisted); err != nil {
			t.Fatalf("failed to get persisted object: %v", err)
		}
		for k, v := range destLabels {
			if persisted.GetLabels()[k] != v {
				t.Errorf("expected persisted label %q=%q, got %q", k, v, persisted.GetLabels()[k])
			}
		}
		if persisted.GetAnnotations()[relatedPrimaryNameAnnotation] != "my-primary" {
			t.Errorf("expected persisted annotation, got %q", persisted.GetAnnotations()[relatedPrimaryNameAnnotation])
		}

		// A second call must be a no-op now that the metadata is present.
		updated, err = syncer.ensureDestMetadataPersisted(t.Context(), log, syncSide{object: persisted, client: destClient})
		if err != nil {
			t.Fatalf("unexpected error on second call: %v", err)
		}
		if updated {
			t.Error("expected updated=false on the second call (idempotent), but got true")
		}
	})

	t.Run("no-op when the syncer has no additional destination metadata", func(t *testing.T) {
		dest := makeCopy()
		destClient := buildFakeClient(dest)

		syncer := &objectSyncer{}

		updated, err := syncer.ensureDestMetadataPersisted(t.Context(), log, syncSide{object: dest, client: destClient})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if updated {
			t.Error("expected updated=false when there are no destLabels/destAnnotations")
		}
	})
}

func TestEnsureFinalizer(t *testing.T) {
	const foreignFinalizer = "example.com/foreign"

	longAgentName := strings.Repeat("a", 63)

	testcases := []struct {
		name            string
		agentName       string
		existing        []string
		expectedUpdated bool
		expected        []string
	}{
		{
			name:            "adds the agent finalizer",
			existing:        []string{foreignFinalizer},
			expectedUpdated: true,
			expected:        []string{foreignFinalizer, testFinalizer},
		},
		{
			name:            "replaces the legacy finalizer",
			existing:        []string{foreignFinalizer, legacyDeletionFinalizer},
			expectedUpdated: true,
			expected:        []string{foreignFinalizer, testFinalizer},
		},
		{
			name:            "leaves the legacy finalizer alone once the agent finalizer exists",
			existing:        []string{legacyDeletionFinalizer, testFinalizer},
			expectedUpdated: false,
			expected:        []string{legacyDeletionFinalizer, testFinalizer},
		},
		{
			name:            "keeps finalizers of other agents",
			existing:        []string{cleanupFinalizer("other-agent")},
			expectedUpdated: true,
			expected:        []string{cleanupFinalizer("other-agent"), testFinalizer},
		},
		{
			name:            "supports maximum-length agent names",
			agentName:       longAgentName,
			existing:        []string{testFinalizer},
			expectedUpdated: true,
			expected:        []string{testFinalizer, cleanupFinalizer(longAgentName)},
		},
	}

	for _, testcase := range testcases {
		t.Run(testcase.name, func(t *testing.T) {
			obj := makeUnstructuredWithStatus("obj", "default", nil)
			obj.SetFinalizers(testcase.existing)

			finalizer := testFinalizer
			if testcase.agentName != "" {
				finalizer = cleanupFinalizer(testcase.agentName)
			}

			if errs := validation.IsQualifiedName(finalizer); len(errs) > 0 {
				t.Fatalf("invalid finalizer %q: %v", finalizer, errs)
			}

			client := newFakeClientBuilder().WithObjects(obj).Build()

			updated, err := ensureFinalizer(t.Context(), zap.NewNop().Sugar(), client, obj, finalizer)
			if err != nil {
				t.Fatalf("ensureFinalizer returned an error: %v", err)
			}

			if updated != testcase.expectedUpdated {
				t.Fatalf("expected updated=%v, got %v", testcase.expectedUpdated, updated)
			}

			assertFinalizers(t, client, obj, testcase.expected)
		})
	}
}

func TestHandleDeletionFinalizers(t *testing.T) {
	otherAgentFinalizer := cleanupFinalizer("other-agent")

	testcases := []struct {
		name     string
		deleting bool
		expected []string
	}{
		{
			name:     "forced deletion only removes the agent finalizer",
			deleting: false,
			expected: []string{legacyDeletionFinalizer, otherAgentFinalizer},
		},
		{
			name:     "deletion of the source also removes the legacy finalizer",
			deleting: true,
			expected: []string{otherAgentFinalizer},
		},
	}

	for _, testcase := range testcases {
		t.Run(testcase.name, func(t *testing.T) {
			source := makeUnstructuredWithStatus("source", "default", nil)
			source.SetFinalizers([]string{legacyDeletionFinalizer, otherAgentFinalizer, testFinalizer})
			if testcase.deleting {
				now := metav1.Now()
				source.SetDeletionTimestamp(&now)
			}

			sourceClient := newFakeClientBuilder().WithObjects(source).Build()

			syncer := objectSyncer{
				blockSourceDeletion: true,
				finalizer:           testFinalizer,
				forceDelete:         !testcase.deleting,
				eventObjSide:        syncSideSource,
			}
			ctx := WithEventRecorder(t.Context(), record.NewFakeRecorder(10))

			requeue, err := syncer.handleDeletion(ctx, zap.NewNop().Sugar(), syncSide{client: sourceClient, object: source}, syncSide{})
			if err != nil {
				t.Fatalf("handleDeletion returned an error: %v", err)
			}

			if !requeue {
				t.Fatal("expected a requeue after removing the finalizer")
			}

			assertFinalizers(t, sourceClient, source, testcase.expected)

			requeue, err = syncer.handleDeletion(ctx, zap.NewNop().Sugar(), syncSide{client: sourceClient, object: source}, syncSide{})
			if err != nil {
				t.Fatalf("handleDeletion returned an error: %v", err)
			}

			if requeue {
				t.Fatal("expected no requeue once the agent finalizer is gone")
			}
		})
	}
}

func assertFinalizers(t *testing.T, client ctrlruntimeclient.Client, obj *unstructured.Unstructured, expected []string) {
	t.Helper()

	current := &unstructured.Unstructured{}
	current.SetGroupVersionKind(obj.GroupVersionKind())

	if err := client.Get(t.Context(), ctrlruntimeclient.ObjectKeyFromObject(obj), current); err != nil {
		t.Fatalf("failed to get object: %v", err)
	}

	if !sets.New(current.GetFinalizers()...).Equal(sets.New(expected...)) {
		t.Fatalf("expected finalizers %v, got %v", expected, current.GetFinalizers())
	}
}

func TestHandleDeletionSharedRelatedObject(t *testing.T) {
	const (
		ownerKey      = relatedOwnerKeyPrefix + "own"
		otherOwnerKey = relatedOwnerKeyPrefix + "other"
	)

	testcases := []struct {
		name              string
		destLabels        map[string]string
		sourceDeleting    bool
		expectDestDeleted bool
		expectLabels      map[string]string
	}{
		{
			name:              "releases a copy still used by other primaries",
			destLabels:        map[string]string{ownerKey: "true", otherOwnerKey: "true"},
			expectDestDeleted: false,
			expectLabels:      map[string]string{otherOwnerKey: "true"},
		},
		{
			name:              "deletes a copy without other owners",
			destLabels:        map[string]string{ownerKey: "true"},
			expectDestDeleted: true,
		},
		{
			name:              "deletes a copy without any owner labels",
			expectDestDeleted: true,
		},
		{
			name:              "deletes a shared copy when the source itself is deleted",
			destLabels:        map[string]string{ownerKey: "true", otherOwnerKey: "true"},
			sourceDeleting:    true,
			expectDestDeleted: true,
		},
	}

	for _, testcase := range testcases {
		t.Run(testcase.name, func(t *testing.T) {
			source := makeUnstructuredWithStatus("source", "default", nil)
			source.SetFinalizers([]string{testFinalizer})
			if testcase.sourceDeleting {
				now := metav1.Now()
				source.SetDeletionTimestamp(&now)
			}

			dest := makeUnstructuredWithStatus("dest", "default", nil)
			dest.SetLabels(testcase.destLabels)

			sourceClient := newFakeClientBuilder().WithObjects(source).Build()
			destClient := newFakeClientBuilder().WithObjects(dest).Build()

			syncer := objectSyncer{
				blockSourceDeletion: true,
				finalizer:           testFinalizer,
				forceDelete:         !testcase.sourceDeleting,
				relatedOwnerKey:     ownerKey,
				eventObjSide:        syncSideSource,
			}
			ctx := WithEventRecorder(t.Context(), record.NewFakeRecorder(10))

			requeue, err := syncer.handleDeletion(ctx, zap.NewNop().Sugar(), syncSide{client: sourceClient, object: source}, syncSide{client: destClient, object: dest})
			if err != nil {
				t.Fatalf("handleDeletion returned an error: %v", err)
			}

			if requeue != testcase.expectDestDeleted {
				t.Fatalf("expected requeue=%v, got %v", testcase.expectDestDeleted, requeue)
			}

			current := &unstructured.Unstructured{}
			current.SetGroupVersionKind(dest.GroupVersionKind())
			err = destClient.Get(t.Context(), ctrlruntimeclient.ObjectKeyFromObject(dest), current)

			if testcase.expectDestDeleted {
				if !apierrors.IsNotFound(err) {
					t.Fatalf("expected destination object to be deleted, got %v", err)
				}
				return
			}

			if err != nil {
				t.Fatalf("failed to get destination object: %v", err)
			}

			if !maps.Equal(current.GetLabels(), testcase.expectLabels) {
				t.Fatalf("expected labels %v, got %v", testcase.expectLabels, current.GetLabels())
			}

			assertFinalizers(t, sourceClient, source, []string{testFinalizer})
		})
	}
}
