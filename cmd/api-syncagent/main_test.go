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
				"/api/v1/namespaces/kcp-system/secrets",
				"/api/v1/namespaces/sample-space/secrets",
				"/api/v1/namespaces/other-space/secrets",
			),
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			requested := sets.New[string]()
			lock := gosync.Mutex{}

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				lock.Lock()
				requested.Insert(r.URL.Path)
				lock.Unlock()

				w.Header().Set("Content-Type", "application/json")
				if r.URL.Query().Get("watch") == "true" {
					// let the reflector fall back to a regular list request
					w.WriteHeader(http.StatusNotFound)
					return
				}

				_, _ = w.Write([]byte(`{"kind":"SecretList","apiVersion":"v1","metadata":{"resourceVersion":"1"},"items":[]}`))
			}))
			defer server.Close()

			opts := NewOptions()
			opts.Namespace = "kcp-system"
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

			// typed Secrets are used by the object state store
			if _, err := localCache.GetInformer(ctx, &corev1.Secret{}); err != nil {
				t.Fatalf("Failed to get typed Secret informer: %v", err)
			}

			// unstructured Secrets are used by related resource watches
			unstructuredSecret := &unstructured.Unstructured{}
			unstructuredSecret.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("Secret"))

			if _, err := localCache.GetInformer(ctx, unstructuredSecret); err != nil {
				t.Fatalf("Failed to get unstructured Secret informer: %v", err)
			}

			go func() {
				_ = localCache.Start(ctx)
			}()

			if !localCache.WaitForCacheSync(ctx) {
				t.Fatal("Cache did not sync.")
			}

			lock.Lock()
			defer lock.Unlock()

			if !requested.Equal(tc.expected) {
				t.Fatalf("Expected requests to %v, but got %v.", sets.List(tc.expected), sets.List(requested))
			}
		})
	}
}
