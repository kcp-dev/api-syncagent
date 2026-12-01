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

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/sets"
	ctrlruntimeclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/manager"
)

// errSecretNamespace is returned for a Secret read outside of --secret-namespaces.
var errSecretNamespace = errors.New("namespace is not in --secret-namespaces")

// secretScope limits Secret reads on the service cluster to a set of namespaces. With
// --secret-namespaces, the Agent may only have namespace-scoped RBAC for Secrets, so every
// Secret read must stay inside these namespaces: cluster-wide requests would be forbidden, and
// a read in another namespace would contradict the documented scope.
type secretScope struct {
	namespaces sets.Set[string]
	scheme     *runtime.Scheme
}

func (s *secretScope) isSecret(obj runtime.Object) bool {
	gvk, err := apiutil.GVKForObject(obj, s.scheme)
	if err != nil {
		return false
	}

	return gvk.Group == "" && gvk.Version == "v1" && (gvk.Kind == "Secret" || gvk.Kind == "SecretList")
}

func (s *secretScope) check(namespace string) error {
	if !s.namespaces.Has(namespace) {
		return fmt.Errorf("cannot read Secrets in namespace %q: %w", namespace, errSecretNamespace)
	}

	return nil
}

func listOptions(opts []ctrlruntimeclient.ListOption) *ctrlruntimeclient.ListOptions {
	listOpts := &ctrlruntimeclient.ListOptions{}
	listOpts.ApplyOptions(opts)

	return listOpts
}

func listNamespace(opts []ctrlruntimeclient.ListOption) string {
	return listOptions(opts).Namespace
}

// secretScopedClient serves Secret reads from the namespace-scoped cache, also for unstructured
// objects, which the default client would read live and cluster-wide. It also refuses Secret
// writes outside of --secret-namespaces: the Agent could not read such a Secret back, so it could
// neither adopt nor clean it up. Other objects use the wrapped client unchanged.
type secretScopedClient struct {
	ctrlruntimeclient.Client
	cache ctrlruntimeclient.Reader
	scope *secretScope
}

func (c *secretScopedClient) Get(ctx context.Context, key ctrlruntimeclient.ObjectKey, obj ctrlruntimeclient.Object, opts ...ctrlruntimeclient.GetOption) error {
	if !c.scope.isSecret(obj) {
		return c.Client.Get(ctx, key, obj, opts...)
	}

	if err := c.scope.check(key.Namespace); err != nil {
		return err
	}

	return c.cache.Get(ctx, key, obj, opts...)
}

// List of Secrets without a namespace returns the Secrets of all --secret-namespaces, because the
// cache holds only these.
func (c *secretScopedClient) List(ctx context.Context, list ctrlruntimeclient.ObjectList, opts ...ctrlruntimeclient.ListOption) error {
	if !c.scope.isSecret(list) {
		return c.Client.List(ctx, list, opts...)
	}

	if namespace := listNamespace(opts); namespace != "" {
		if err := c.scope.check(namespace); err != nil {
			return err
		}
	}

	return c.cache.List(ctx, list, opts...)
}

func (c *secretScopedClient) checkWrite(obj ctrlruntimeclient.Object) error {
	if c.scope.isSecret(obj) {
		return c.scope.check(obj.GetNamespace())
	}

	return nil
}

func (c *secretScopedClient) Create(ctx context.Context, obj ctrlruntimeclient.Object, opts ...ctrlruntimeclient.CreateOption) error {
	if err := c.checkWrite(obj); err != nil {
		return err
	}

	return c.Client.Create(ctx, obj, opts...)
}

func (c *secretScopedClient) Update(ctx context.Context, obj ctrlruntimeclient.Object, opts ...ctrlruntimeclient.UpdateOption) error {
	if err := c.checkWrite(obj); err != nil {
		return err
	}

	return c.Client.Update(ctx, obj, opts...)
}

func (c *secretScopedClient) Patch(ctx context.Context, obj ctrlruntimeclient.Object, patch ctrlruntimeclient.Patch, opts ...ctrlruntimeclient.PatchOption) error {
	if err := c.checkWrite(obj); err != nil {
		return err
	}

	return c.Client.Patch(ctx, obj, patch, opts...)
}

func (c *secretScopedClient) Delete(ctx context.Context, obj ctrlruntimeclient.Object, opts ...ctrlruntimeclient.DeleteOption) error {
	if err := c.checkWrite(obj); err != nil {
		return err
	}

	return c.Client.Delete(ctx, obj, opts...)
}

func (c *secretScopedClient) DeleteAllOf(ctx context.Context, obj ctrlruntimeclient.Object, opts ...ctrlruntimeclient.DeleteAllOfOption) error {
	if c.scope.isSecret(obj) {
		deleteOpts := &ctrlruntimeclient.DeleteAllOfOptions{}
		deleteOpts.ApplyOptions(opts)

		if err := c.scope.check(deleteOpts.Namespace); err != nil {
			return err
		}
	}

	return c.Client.DeleteAllOf(ctx, obj, opts...)
}

// Apply checks server-side apply configurations like the other writes. The Agent applies
// unstructured objects; typed apply configurations are checked through their kind and namespace.
func (c *secretScopedClient) Apply(ctx context.Context, obj runtime.ApplyConfiguration, opts ...ctrlruntimeclient.ApplyOption) error {
	if isSecret, namespace := secretApplyTarget(obj); isSecret {
		if err := c.scope.check(namespace); err != nil {
			return err
		}
	}

	return c.Client.Apply(ctx, obj, opts...)
}

func secretApplyTarget(obj runtime.ApplyConfiguration) (isSecret bool, namespace string) {
	isCoreSecret := func(apiVersion, kind string) bool {
		gv, err := schema.ParseGroupVersion(apiVersion)
		return err == nil && gv == corev1.SchemeGroupVersion && kind == "Secret"
	}

	switch ac := obj.(type) {
	case interface {
		GetAPIVersion() string
		GetKind() string
		GetNamespace() string
	}:
		// an unstructured object, as returned by client.ApplyConfigurationFromUnstructured
		return isCoreSecret(ac.GetAPIVersion(), ac.GetKind()), ac.GetNamespace()
	case interface {
		GetAPIVersion() *string
		GetKind() *string
		GetNamespace() *string
	}:
		deref := func(s *string) string {
			if s == nil {
				return ""
			}
			return *s
		}

		return isCoreSecret(deref(ac.GetAPIVersion()), deref(ac.GetKind())), deref(ac.GetNamespace())
	}

	return false, ""
}

// Status and SubResource return clients that apply the same namespace check to the parent
// object. Secrets have no subresources today, so this only keeps the guarantee complete.
func (c *secretScopedClient) Status() ctrlruntimeclient.SubResourceWriter {
	return &secretScopedSubResourceWriter{writer: c.Client.Status(), client: c}
}

func (c *secretScopedClient) SubResource(subResource string) ctrlruntimeclient.SubResourceClient {
	inner := c.Client.SubResource(subResource)
	return &secretScopedSubResource{
		secretScopedSubResourceWriter: secretScopedSubResourceWriter{writer: inner, client: c},
		reader:                        inner,
	}
}

// secretScopedSubResourceWriter checks the parent object of subresource writes.
type secretScopedSubResourceWriter struct {
	writer ctrlruntimeclient.SubResourceWriter
	client *secretScopedClient
}

// secretScopedSubResource adds the checked subresource read.
type secretScopedSubResource struct {
	secretScopedSubResourceWriter
	reader ctrlruntimeclient.SubResourceReader
}

func (s *secretScopedSubResource) Get(ctx context.Context, obj ctrlruntimeclient.Object, subResource ctrlruntimeclient.Object, opts ...ctrlruntimeclient.SubResourceGetOption) error {
	if err := s.client.checkWrite(obj); err != nil {
		return err
	}

	return s.reader.Get(ctx, obj, subResource, opts...)
}

func (s *secretScopedSubResourceWriter) Create(ctx context.Context, obj ctrlruntimeclient.Object, subResource ctrlruntimeclient.Object, opts ...ctrlruntimeclient.SubResourceCreateOption) error {
	if err := s.client.checkWrite(obj); err != nil {
		return err
	}

	return s.writer.Create(ctx, obj, subResource, opts...)
}

func (s *secretScopedSubResourceWriter) Update(ctx context.Context, obj ctrlruntimeclient.Object, opts ...ctrlruntimeclient.SubResourceUpdateOption) error {
	if err := s.client.checkWrite(obj); err != nil {
		return err
	}

	return s.writer.Update(ctx, obj, opts...)
}

func (s *secretScopedSubResourceWriter) Patch(ctx context.Context, obj ctrlruntimeclient.Object, patch ctrlruntimeclient.Patch, opts ...ctrlruntimeclient.SubResourcePatchOption) error {
	if err := s.client.checkWrite(obj); err != nil {
		return err
	}

	return s.writer.Patch(ctx, obj, patch, opts...)
}

func (s *secretScopedSubResourceWriter) Apply(ctx context.Context, obj runtime.ApplyConfiguration, opts ...ctrlruntimeclient.SubResourceApplyOption) error {
	if isSecret, namespace := secretApplyTarget(obj); isSecret {
		if err := s.client.scope.check(namespace); err != nil {
			return err
		}
	}

	return s.writer.Apply(ctx, obj, opts...)
}

// secretScopedReader keeps reads live (uncached) and limits Secret reads to --secret-namespaces.
// A List of Secrets without a namespace is sent as one request per namespace.
type secretScopedReader struct {
	ctrlruntimeclient.Reader
	scope *secretScope
}

func (r *secretScopedReader) Get(ctx context.Context, key ctrlruntimeclient.ObjectKey, obj ctrlruntimeclient.Object, opts ...ctrlruntimeclient.GetOption) error {
	if r.scope.isSecret(obj) {
		if err := r.scope.check(key.Namespace); err != nil {
			return err
		}
	}

	return r.Reader.Get(ctx, key, obj, opts...)
}

func (r *secretScopedReader) List(ctx context.Context, list ctrlruntimeclient.ObjectList, opts ...ctrlruntimeclient.ListOption) error {
	if !r.scope.isSecret(list) {
		return r.Reader.List(ctx, list, opts...)
	}

	if namespace := listNamespace(opts); namespace != "" {
		if err := r.scope.check(namespace); err != nil {
			return err
		}

		return r.Reader.List(ctx, list, opts...)
	}

	// Each namespace is a separate request, so a page of one request is not a page of the result.
	if listOpts := listOptions(opts); listOpts.Limit > 0 || listOpts.Continue != "" {
		return errors.New("a paginated List of Secrets needs a namespace when --secret-namespaces is set")
	}

	var items []runtime.Object
	for _, namespace := range sets.List(r.scope.namespaces) {
		part, ok := list.DeepCopyObject().(ctrlruntimeclient.ObjectList)
		if !ok {
			return fmt.Errorf("cannot copy %T", list)
		}

		if err := r.Reader.List(ctx, part, append(opts, ctrlruntimeclient.InNamespace(namespace))...); err != nil {
			return err
		}

		partItems, err := meta.ExtractList(part)
		if err != nil {
			return err
		}

		items = append(items, partItems...)
	}

	return meta.SetList(list, items)
}

// secretScopedManager hands out a client and an API reader that respect --secret-namespaces.
type secretScopedManager struct {
	manager.Manager
	client    ctrlruntimeclient.Client
	apiReader ctrlruntimeclient.Reader
}

func newSecretScopedManager(mgr manager.Manager, namespaces sets.Set[string]) manager.Manager {
	scope := &secretScope{namespaces: namespaces, scheme: mgr.GetScheme()}

	return &secretScopedManager{
		Manager:   mgr,
		client:    &secretScopedClient{Client: mgr.GetClient(), cache: mgr.GetCache(), scope: scope},
		apiReader: &secretScopedReader{Reader: mgr.GetAPIReader(), scope: scope},
	}
}

func (m *secretScopedManager) GetClient() ctrlruntimeclient.Client {
	return m.client
}

func (m *secretScopedManager) GetAPIReader() ctrlruntimeclient.Reader {
	return m.apiReader
}
