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

package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	gosync "sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	ctrlruntimeclient "sigs.k8s.io/controller-runtime/pkg/client"
)

// TestLocalCacheSecretRequestScope checks which Secret list/watch requests the local cache sends
// to the service cluster. Namespace-scoped RBAC cannot authorize requests on /api/v1/secrets.
func TestLocalCacheSecretRequestScope(t *testing.T) {
	testcases := []struct {
		name             string
		secretNamespaces []string
		expected         sets.Set[string]
	}{
		{
			name:     "without --secret-namespaces, Secrets are cached cluster-wide",
			expected: sets.New("/api/v1/secrets"),
		},
		{
			name:             "with --secret-namespaces, only the given namespaces and the agent namespace are cached",
			secretNamespaces: []string{"sample-space", "other-space", "sample-space"},
			expected: sets.New(
				"/api/v1/namespaces/"+testAgentNamespace+"/secrets",
				"/api/v1/namespaces/sample-space/secrets",
				"/api/v1/namespaces/other-space/secrets",
			),
		},
	}

	informers := map[string]func() ctrlruntimeclient.Object{
		// typed Secrets are used by the object state store
		"typed": func() ctrlruntimeclient.Object { return &corev1.Secret{} },
		// unstructured Secrets are used by primary objects and related resources
		"unstructured": func() ctrlruntimeclient.Object {
			obj := &unstructured.Unstructured{}
			obj.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("Secret"))
			return obj
		},
	}

	for _, tc := range testcases {
		for informerName, newObject := range informers {
			t.Run(tc.name+"/"+informerName, func(t *testing.T) {
				lists := sets.New[string]()
				watches := sets.New[string]()
				lock := gosync.Mutex{}

				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")

					lock.Lock()
					if isWatch(r) {
						watches.Insert(r.URL.Path)
					} else {
						lists.Insert(r.URL.Path)
					}
					lock.Unlock()

					if isWatch(r) {
						// let the reflector fall back to a regular list request
						w.WriteHeader(http.StatusNotFound)
						return
					}

					_, _ = w.Write([]byte(`{"kind":"SecretList","apiVersion":"v1","metadata":{"resourceVersion":"1"},"items":[]}`))
				}))
				defer server.Close()

				opts := NewOptions()
				opts.Namespace = testAgentNamespace
				opts.SecretNamespaces = tc.secretNamespaces

				scheme, err := newLocalScheme()
				if err != nil {
					t.Fatalf("Failed to create scheme: %v", err)
				}

				mapper := meta.NewDefaultRESTMapper(nil)
				mapper.Add(corev1.SchemeGroupVersion.WithKind("Secret"), meta.RESTScopeNamespace)

				cacheOpts := newLocalCacheOptions(opts)
				cacheOpts.Scheme = scheme
				cacheOpts.Mapper = mapper

				localCache, err := cache.New(&rest.Config{Host: server.URL}, cacheOpts)
				if err != nil {
					t.Fatalf("Failed to create cache: %v", err)
				}

				ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
				defer cancel()

				if _, err := localCache.GetInformer(ctx, newObject()); err != nil {
					t.Fatalf("Failed to get Secret informer: %v", err)
				}

				go func() {
					_ = localCache.Start(ctx)
				}()

				if !localCache.WaitForCacheSync(ctx) {
					t.Fatal("Cache did not sync.")
				}

				// The reflector starts its watches after the initial list, so wait for all of them.
				deadline := time.Now().Add(10 * time.Second)
				for {
					lock.Lock()
					done := watches.IsSuperset(tc.expected)
					lock.Unlock()

					if done || time.Now().After(deadline) {
						break
					}

					time.Sleep(10 * time.Millisecond)
				}

				lock.Lock()
				defer lock.Unlock()

				if !lists.Equal(tc.expected) {
					t.Fatalf("Expected list requests to %v, but got %v.", sets.List(tc.expected), sets.List(lists))
				}

				if !watches.Equal(tc.expected) {
					t.Fatalf("Expected watch requests to %v, but got %v.", sets.List(tc.expected), sets.List(watches))
				}
			})
		}
	}
}
