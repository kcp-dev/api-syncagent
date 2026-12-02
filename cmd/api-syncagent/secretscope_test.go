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
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	gosync "sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	corev1ac "k8s.io/client-go/applyconfigurations/core/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	ctrlruntimeclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
)

const testAgentNamespace = "kcp-system"

func isWatch(r *http.Request) bool {
	return r.URL.Query().Get("watch") == "true"
}

// namespacedSecretServer serves Secrets only through namespaced paths, like an API server would
// for an Agent with namespace-scoped RBAC: cluster-wide Secret requests are forbidden. It records
// each request as "<verb> <path>", with verb list, watch or get.
type namespacedSecretServer struct {
	*httptest.Server

	lock     gosync.Mutex
	requests []string
}

func newNamespacedSecretServer(t *testing.T) *namespacedSecretServer {
	t.Helper()

	s := &namespacedSecretServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		// discovery for the RESTMapper
		switch r.URL.Path {
		case "/api":
			_, _ = w.Write([]byte(`{"kind":"APIVersions","versions":["v1"]}`))
			return
		case "/api/v1":
			_, _ = w.Write([]byte(`{"kind":"APIResourceList","groupVersion":"v1","resources":[{"name":"secrets","singularName":"secret","namespaced":true,"kind":"Secret","verbs":["get","list","watch"]}]}`))
			return
		case "/apis":
			_, _ = w.Write([]byte(`{"kind":"APIGroupList","apiVersion":"v1","groups":[]}`))
			return
		}

		verb := "get"
		if isWatch(r) {
			verb = "watch"
		} else if strings.HasSuffix(r.URL.Path, "/secrets") {
			verb = "list"
		}

		s.lock.Lock()
		s.requests = append(s.requests, verb+" "+r.URL.Path)
		s.lock.Unlock()

		if !strings.HasPrefix(r.URL.Path, "/api/v1/namespaces/") {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Forbidden","code":403}`))
			return
		}

		if verb == "watch" {
			// let the reflector fall back to a regular list request
			w.WriteHeader(http.StatusNotFound)
			return
		}

		namespace := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/namespaces/"), "/")[0]
		secret := fmt.Sprintf(`{"kind":"Secret","apiVersion":"v1","metadata":{"name":"credentials","namespace":%q,"resourceVersion":"1"}}`, namespace)

		if verb == "get" {
			_, _ = w.Write([]byte(secret))
			return
		}

		_, _ = fmt.Fprintf(w, `{"kind":"SecretList","apiVersion":"v1","metadata":{"resourceVersion":"1"},"items":[%s]}`, secret)
	}))
	t.Cleanup(s.Close)

	return s
}

func (s *namespacedSecretServer) recorded() []string {
	s.lock.Lock()
	defer s.lock.Unlock()

	return append([]string(nil), s.requests...)
}

func (s *namespacedSecretServer) reset() {
	s.lock.Lock()
	defer s.lock.Unlock()

	s.requests = nil
}

func unstructuredSecret() *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("Secret"))

	return obj
}

func unstructuredSecretList() *unstructured.UnstructuredList {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("SecretList"))

	return list
}

// newScopedClients returns the scoped client (backed by a started, namespace-scoped cache) and the
// scoped live reader for --namespace=kcp-system and --secret-namespaces=sample-space.
func newScopedClients(ctx context.Context, t *testing.T, server *namespacedSecretServer) (ctrlruntimeclient.Client, ctrlruntimeclient.Reader) {
	t.Helper()

	opts := NewOptions()
	opts.Namespace = testAgentNamespace
	opts.SecretNamespaces = []string{"sample-space"}

	scheme, err := newLocalScheme()
	if err != nil {
		t.Fatalf("Failed to create scheme: %v", err)
	}

	cfg := &rest.Config{Host: server.URL}

	httpClient, err := rest.HTTPClientFor(cfg)
	if err != nil {
		t.Fatalf("Failed to create HTTP client: %v", err)
	}

	mapper, err := apiutil.NewDynamicRESTMapper(cfg, httpClient)
	if err != nil {
		t.Fatalf("Failed to create RESTMapper: %v", err)
	}

	cacheOpts := newLocalCacheOptions(opts)
	cacheOpts.Scheme = scheme
	cacheOpts.Mapper = mapper

	localCache, err := cache.New(cfg, cacheOpts)
	if err != nil {
		t.Fatalf("Failed to create cache: %v", err)
	}

	go func() {
		_ = localCache.Start(ctx)
	}()

	if !localCache.WaitForCacheSync(ctx) {
		t.Fatal("Cache did not start.")
	}

	// the default manager client: cached for typed objects, live for unstructured objects
	liveClient, err := ctrlruntimeclient.New(cfg, ctrlruntimeclient.Options{Scheme: scheme, Mapper: mapper})
	if err != nil {
		t.Fatalf("Failed to create client: %v", err)
	}

	scope := &secretScope{namespaces: secretCacheNamespaces(opts), scheme: scheme, mapper: mapper}

	return &secretScopedClient{Client: liveClient, cache: localCache, scope: scope},
		&secretScopedReader{Reader: liveClient, scope: scope}
}

func TestSecretScopedClientReadsUnstructuredSecretsFromTheCache(t *testing.T) {
	server := newNamespacedSecretServer(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	client, _ := newScopedClients(ctx, t, server)

	// the primary object lookup and the related resource resolution use unstructured Secrets
	secret := unstructuredSecret()
	if err := client.Get(ctx, types.NamespacedName{Namespace: "sample-space", Name: "credentials"}, secret); err != nil {
		t.Fatalf("Failed to get Secret: %v", err)
	}

	list := unstructuredSecretList()
	if err := client.List(ctx, list); err != nil {
		t.Fatalf("Failed to list Secrets: %v", err)
	}

	if namespaces := sets.New[string](); len(list.Items) != 2 {
		t.Fatalf("Expected the Secrets of the two cached namespaces, but got %d.", len(list.Items))
	} else {
		for _, item := range list.Items {
			namespaces.Insert(item.GetNamespace())
		}

		if !namespaces.Equal(sets.New(testAgentNamespace, "sample-space")) {
			t.Fatalf("Expected Secrets from kcp-system and sample-space, but got %v.", sets.List(namespaces))
		}
	}

	for _, request := range server.recorded() {
		if !strings.HasPrefix(request, "list /api/v1/namespaces/") && !strings.HasPrefix(request, "watch /api/v1/namespaces/") {
			t.Errorf("Expected only namespaced list and watch requests from the cache, but got %q.", request)
		}
	}
}

func TestSecretScopedClientRejectsOtherNamespaces(t *testing.T) {
	server := newNamespacedSecretServer(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	client, reader := newScopedClients(ctx, t, server)

	key := types.NamespacedName{Namespace: "other-space", Name: "credentials"}

	for name, read := range map[string]func() error{
		"client get": func() error { return client.Get(ctx, key, unstructuredSecret()) },
		"client list": func() error {
			return client.List(ctx, unstructuredSecretList(), ctrlruntimeclient.InNamespace("other-space"))
		},
		"typed get":  func() error { return client.Get(ctx, key, &corev1.Secret{}) },
		"reader get": func() error { return reader.Get(ctx, key, unstructuredSecret()) },
		"reader list": func() error {
			return reader.List(ctx, unstructuredSecretList(), ctrlruntimeclient.InNamespace("other-space"))
		},
		"client create": func() error {
			secret := unstructuredSecret()
			secret.SetNamespace("other-space")
			secret.SetName("credentials")
			return client.Create(ctx, secret)
		},
		"client delete": func() error {
			return client.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "other-space", Name: "credentials"}})
		},
		"client apply": func() error {
			secret := unstructuredSecret()
			secret.SetNamespace("other-space")
			secret.SetName("credentials")
			return client.Apply(ctx, ctrlruntimeclient.ApplyConfigurationFromUnstructured(secret), ctrlruntimeclient.FieldOwner("test"))
		},
		"typed apply": func() error {
			return client.Apply(ctx, corev1ac.Secret("credentials", "other-space"), ctrlruntimeclient.FieldOwner("test"))
		},
		"apply with a noncanonical core version": func() error {
			secret := unstructuredSecret()
			secret.SetAPIVersion("/v1")
			secret.SetNamespace("other-space")
			secret.SetName("credentials")
			return client.Apply(ctx, ctrlruntimeclient.ApplyConfigurationFromUnstructured(secret), ctrlruntimeclient.FieldOwner("test"))
		},
		"status update": func() error {
			return client.Status().Update(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "other-space", Name: "credentials"}})
		},
		"subresource patch": func() error {
			secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "other-space", Name: "credentials"}}
			return client.SubResource("anything").Patch(ctx, secret, ctrlruntimeclient.MergeFrom(secret.DeepCopy()))
		},
		"client delete all": func() error {
			return client.DeleteAllOf(ctx, &corev1.Secret{}, ctrlruntimeclient.InNamespace("other-space"))
		},
	} {
		if err := read(); !errors.Is(err, errSecretNamespace) {
			t.Errorf("%s: expected errSecretNamespace, but got %v.", name, err)
		}
	}

	for _, request := range server.recorded() {
		if strings.Contains(request, "/other-space/") {
			t.Errorf("Expected no request to other-space, but got %q.", request)
		}
	}
}

// TestSecretScopedReaderStaysLiveAndNamespaced covers the pre-delete confirmation, which reads the
// origin side live. A List without a namespace must not become a cluster-wide request.
func TestSecretScopedReaderStaysLiveAndNamespaced(t *testing.T) {
	server := newNamespacedSecretServer(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	_, reader := newScopedClients(ctx, t, server)
	server.reset()

	if err := reader.Get(ctx, types.NamespacedName{Namespace: "sample-space", Name: "credentials"}, unstructuredSecret()); err != nil {
		t.Fatalf("Failed to get Secret: %v", err)
	}

	list := unstructuredSecretList()
	if err := reader.List(ctx, list); err != nil {
		t.Fatalf("Failed to list Secrets: %v", err)
	}

	if len(list.Items) != 2 {
		t.Fatalf("Expected 2 Secrets, but got %d.", len(list.Items))
	}

	typedList := &corev1.SecretList{}
	if err := reader.List(ctx, typedList); err != nil {
		t.Fatalf("Failed to list typed Secrets: %v", err)
	}

	if len(typedList.Items) != 2 {
		t.Fatalf("Expected 2 typed Secrets, but got %d.", len(typedList.Items))
	}

	expected := sets.New(
		"get /api/v1/namespaces/sample-space/secrets/credentials",
		"list /api/v1/namespaces/"+testAgentNamespace+"/secrets",
		"list /api/v1/namespaces/sample-space/secrets",
	)

	if got := sets.New(server.recorded()...); !got.Equal(expected) {
		t.Fatalf("Expected live requests %v, but got %v.", sets.List(expected), sets.List(got))
	}
}

func TestSecretScopedReaderRejectsPagedListWithoutNamespace(t *testing.T) {
	server := newNamespacedSecretServer(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	_, reader := newScopedClients(ctx, t, server)
	server.reset()

	if err := reader.List(ctx, unstructuredSecretList(), ctrlruntimeclient.Limit(1)); err == nil {
		t.Fatal("Expected an error for a paginated List of Secrets without a namespace.")
	}

	if err := reader.List(ctx, unstructuredSecretList(), ctrlruntimeclient.InNamespace("sample-space"), ctrlruntimeclient.Limit(1)); err != nil {
		t.Fatalf("Expected a paginated List in one namespace to work, but got %v.", err)
	}

	if got := sets.New(server.recorded()...); !got.Equal(sets.New("list /api/v1/namespaces/sample-space/secrets")) {
		t.Fatalf("Expected one namespaced list request, but got %v.", sets.List(got))
	}
}

func TestSecretScopedClientAppliesInAllowedNamespaces(t *testing.T) {
	server := newNamespacedSecretServer(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	client, _ := newScopedClients(ctx, t, server)
	server.reset()

	secret := unstructuredSecret()
	secret.SetNamespace("sample-space")
	secret.SetName("credentials")

	if err := client.Apply(ctx, ctrlruntimeclient.ApplyConfigurationFromUnstructured(secret), ctrlruntimeclient.FieldOwner("test")); err != nil {
		t.Fatalf("Failed to apply Secret: %v", err)
	}

	if got := sets.New(server.recorded()...); !got.Equal(sets.New("get /api/v1/namespaces/sample-space/secrets/credentials")) {
		t.Fatalf("Expected one apply request in sample-space, but got %v.", sets.List(got))
	}
}

func TestSecretScopedClientStatusIsWriterOnly(t *testing.T) {
	client := &secretScopedClient{Client: buildStatusTestClient(t), scope: &secretScope{namespaces: sets.New(testAgentNamespace), mapper: meta.NewDefaultRESTMapper(nil)}}

	if _, ok := client.Status().(ctrlruntimeclient.SubResourceReader); ok {
		t.Fatal("Status() must return a writer without a Get method.")
	}
}

func buildStatusTestClient(t *testing.T) ctrlruntimeclient.Client {
	t.Helper()

	scheme, err := newLocalScheme()
	if err != nil {
		t.Fatalf("Failed to create scheme: %v", err)
	}

	client, err := ctrlruntimeclient.New(&rest.Config{Host: "https://127.0.0.1:1"}, ctrlruntimeclient.Options{Scheme: scheme, Mapper: meta.NewDefaultRESTMapper(nil)})
	if err != nil {
		t.Fatalf("Failed to create client: %v", err)
	}

	return client
}

// TestSecretScopedClientRejectsSecretKindAliases covers kinds other than Secret that the discovery
// RESTMapper also maps to Secrets, such as the lowercase "secret". Without a check they would pass
// the scope as non-Secrets.
func TestSecretScopedClientRejectsSecretKindAliases(t *testing.T) {
	server := newNamespacedSecretServer(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	client, reader := newScopedClients(ctx, t, server)

	// warm the client's resource cache with the canonical kinds first
	if err := client.List(ctx, unstructuredSecretList()); err != nil {
		t.Fatalf("Failed to list Secrets: %v", err)
	}

	if err := reader.List(ctx, unstructuredSecretList()); err != nil {
		t.Fatalf("Failed to list Secrets: %v", err)
	}

	server.reset()

	// a single object with a list kind and list shape: the client would send it to Secrets
	listShaped := func() *unstructured.Unstructured {
		obj := &unstructured.Unstructured{Object: map[string]any{"items": []any{}}}
		obj.SetAPIVersion("v1")
		obj.SetKind("SecretList")
		obj.SetNamespace("sample-space")
		obj.SetName("credentials")

		return obj
	}

	alias := func() *unstructured.Unstructured {
		obj := &unstructured.Unstructured{}
		obj.SetAPIVersion("v1")
		obj.SetKind("secret")
		obj.SetNamespace("sample-space")
		obj.SetName("credentials")

		return obj
	}

	aliasList := &unstructured.UnstructuredList{}
	aliasList.SetAPIVersion("v1")
	aliasList.SetKind("secretList")

	key := types.NamespacedName{Namespace: "sample-space", Name: "credentials"}

	calls := map[string]func() error{
		"client get":    func() error { return client.Get(ctx, key, alias()) },
		"client list":   func() error { return client.List(ctx, aliasList.DeepCopy()) },
		"client create": func() error { return client.Create(ctx, alias()) },
		"client delete": func() error { return client.Delete(ctx, alias()) },
		"client apply": func() error {
			return client.Apply(ctx, ctrlruntimeclient.ApplyConfigurationFromUnstructured(alias()), ctrlruntimeclient.FieldOwner("test"))
		},
		"status update": func() error { return client.Status().Update(ctx, alias()) },
		"reader get":    func() error { return reader.Get(ctx, key, alias()) },
		"reader list":   func() error { return reader.List(ctx, aliasList.DeepCopy()) },

		"list kind get":    func() error { return client.Get(ctx, key, listShaped()) },
		"list kind create": func() error { return client.Create(ctx, listShaped()) },
		"list kind apply": func() error {
			return client.Apply(ctx, ctrlruntimeclient.ApplyConfigurationFromUnstructured(listShaped()), ctrlruntimeclient.FieldOwner("test"))
		},
		"list kind status apply": func() error {
			return client.Status().Apply(ctx, ctrlruntimeclient.ApplyConfigurationFromUnstructured(listShaped()), &ctrlruntimeclient.SubResourceApplyOptions{})
		},
		"list kind reader get": func() error { return reader.Get(ctx, key, listShaped()) },
	}

	for name, call := range calls {
		if err := call(); !errors.Is(err, errSecretKindAlias) {
			t.Errorf("%s: expected errSecretKindAlias, but got %v.", name, err)
		}
	}

	if got := server.recorded(); len(got) > 0 {
		t.Fatalf("Expected no Secret requests, but got %v.", got)
	}
}

func TestSecretScopedReaderKeepsCallerListOptions(t *testing.T) {
	server := newNamespacedSecretServer(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	_, reader := newScopedClients(ctx, t, server)

	// spare capacity, so an append in the reader could write into this array
	opts := make([]ctrlruntimeclient.ListOption, 1, 2)
	opts[0] = ctrlruntimeclient.MatchingLabels{}

	if err := reader.List(ctx, unstructuredSecretList(), opts...); err != nil {
		t.Fatalf("Failed to list Secrets: %v", err)
	}

	if spare := opts[:2][1]; spare != nil {
		t.Fatalf("The reader wrote %v into the caller's options.", spare)
	}
}

// opaqueApplyConfiguration is an apply configuration without apiVersion, kind or namespace getters.
type opaqueApplyConfiguration struct{}

func (opaqueApplyConfiguration) IsApplyConfiguration() {}

func TestSecretScopedClientRefusesUncheckableRequests(t *testing.T) {
	server := newNamespacedSecretServer(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	client, _ := newScopedClients(ctx, t, server)
	server.reset()

	// <namespace>/secrets is the Secret collection of that namespace
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "other-space"}}
	secrets := client.SubResource("secrets")

	if err := secrets.Get(ctx, namespace, &corev1.Secret{}); !errors.Is(err, errSecretSubResource) {
		t.Errorf("subresource get: expected errSecretSubResource, but got %v.", err)
	}

	if err := secrets.Create(ctx, namespace, &corev1.Secret{}); !errors.Is(err, errSecretSubResource) {
		t.Errorf("subresource create: expected errSecretSubResource, but got %v.", err)
	}

	if err := secrets.Apply(ctx, ctrlruntimeclient.ApplyConfigurationFromUnstructured(unstructuredSecret())); !errors.Is(err, errSecretSubResource) {
		t.Errorf("subresource apply: expected errSecretSubResource, but got %v.", err)
	}

	if err := client.Apply(ctx, opaqueApplyConfiguration{}); err == nil || !strings.Contains(err.Error(), "--secret-namespaces") {
		t.Errorf("apply: expected the scope to refuse an apply configuration without a kind, but got %v.", err)
	}

	if got := server.recorded(); len(got) > 0 {
		t.Fatalf("Expected no Secret requests, but got %v.", got)
	}
}

// flippingNamespace returns sample-space on its first evaluation and other-space afterwards.
type flippingNamespace struct {
	calls int
}

func (f *flippingNamespace) namespace() string {
	f.calls++
	if f.calls == 1 {
		return "sample-space"
	}

	return "other-space"
}

func (f *flippingNamespace) ApplyToList(opts *ctrlruntimeclient.ListOptions) {
	opts.Namespace = f.namespace()
}

func (f *flippingNamespace) ApplyToDeleteAllOf(opts *ctrlruntimeclient.DeleteAllOfOptions) {
	opts.Namespace = f.namespace()
}

func TestSecretScopeEvaluatesOptionsOnce(t *testing.T) {
	server := newNamespacedSecretServer(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	client, reader := newScopedClients(ctx, t, server)
	server.reset()

	listOpt := &flippingNamespace{}
	if err := reader.List(ctx, unstructuredSecretList(), listOpt); err != nil {
		t.Fatalf("Failed to list Secrets: %v", err)
	}

	deleteOpt := &flippingNamespace{}
	// the test server does not implement deletecollection, only the request path matters
	_ = client.DeleteAllOf(ctx, &corev1.Secret{}, deleteOpt)

	if listOpt.calls != 1 || deleteOpt.calls != 1 {
		t.Errorf("Expected each option to be evaluated once, but got %d (list) and %d (delete).", listOpt.calls, deleteOpt.calls)
	}

	for _, request := range server.recorded() {
		if strings.Contains(request, "other-space") {
			t.Fatalf("Expected no request in other-space, but got %v.", server.recorded())
		}
	}
}

func TestSecretScopedReaderClearsAggregateListMetadata(t *testing.T) {
	server := newNamespacedSecretServer(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	_, reader := newScopedClients(ctx, t, server)

	// a list that an earlier paginated request filled
	list := unstructuredSecretList()
	remaining := int64(5)
	list.SetContinue("old-token")
	list.SetRemainingItemCount(&remaining)
	list.SetResourceVersion("42")

	if err := reader.List(ctx, list); err != nil {
		t.Fatalf("Failed to list Secrets: %v", err)
	}

	if list.GetContinue() != "" || list.GetRemainingItemCount() != nil || list.GetResourceVersion() != "" {
		t.Fatalf("Expected no list metadata on an aggregate list, but got continue %q, remainingItemCount %v, resourceVersion %q.",
			list.GetContinue(), list.GetRemainingItemCount(), list.GetResourceVersion())
	}

	if len(list.Items) == 0 {
		t.Fatal("Expected Secrets in the aggregate list.")
	}
}
