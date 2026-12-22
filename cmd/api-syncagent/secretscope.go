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
	"strings"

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

// errSecretKindAlias is returned for a Secret request that does not use the kind Secret, for
// example the lowercase alias "secret" that discovery also maps to Secrets. The cache and its
// namespace restriction are keyed by the canonical kind, so such a request could leave the scope.
var errSecretKindAlias = errors.New("a Secret request must use the kind Secret when --secret-namespaces is set")

// errSecretSubResource is returned for the subresource "secrets", which reaches the Secrets of a
// Namespace parent without a namespace check.
var errSecretSubResource = errors.New("the subresource secrets is not allowed when --secret-namespaces is set")

var secretsResource = corev1.SchemeGroupVersion.WithResource("secrets").GroupResource()

// secretScope limits Secret reads on the service cluster to a set of namespaces. With
// --secret-namespaces, the Agent may only have namespace-scoped RBAC for Secrets, so every
// Secret read must stay inside these namespaces: cluster-wide requests would be forbidden, and
// a read in another namespace would contradict the documented scope.
type secretScope struct {
	namespaces sets.Set[string]
	scheme     *runtime.Scheme
	mapper     meta.RESTMapper
}

// isSecret reports whether obj, used in a List call (list) or in a call for one object, is for
// Secrets.
func (s *secretScope) isSecret(obj runtime.Object, list bool) (bool, error) {
	gvk, err := apiutil.GVKForObject(obj, s.scheme)
	if err != nil {
		return false, err
	}

	return s.isSecretKind(gvk, list)
}

// isSecretKind accepts only the canonical kinds for Secrets: Secret for one object and SecretList
// for a List call. Every other kind that could reach the Secrets resource returns
// errSecretKindAlias. The client removes a List suffix when the object has list shape and caches
// the result by kind, so both the kind and the kind without the suffix are resolved with the
// client's RESTMapper, independent of the object's shape. This covers aliases such as the
// lowercase "secret" from discovery.
func (s *secretScope) isSecretKind(gvk schema.GroupVersionKind, list bool) (bool, error) {
	if gvk.Group != "" {
		// the RESTMapper keeps the group, so only the core group has Secrets
		return false, nil
	}

	canonical := "Secret"
	if list {
		canonical = "SecretList"
	}

	if gvk.Version == "v1" && gvk.Kind == canonical {
		return true, nil
	}

	kinds := []string{gvk.Kind}
	if itemKind, ok := strings.CutSuffix(gvk.Kind, "List"); ok {
		kinds = append(kinds, itemKind)
	}

	for _, kind := range kinds {
		mapping, err := s.mapper.RESTMapping(schema.GroupKind{Kind: kind}, gvk.Version)
		if meta.IsNoMatchError(err) {
			continue
		}

		if err != nil {
			return false, err
		}

		if mapping.Resource.GroupResource() == secretsResource {
			return false, fmt.Errorf("kind %q: %w", gvk.Kind, errSecretKindAlias)
		}
	}

	return false, nil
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
	isSecret, err := c.scope.isSecret(obj, false)
	if err != nil {
		return err
	}

	if !isSecret {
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
	isSecret, err := c.scope.isSecret(list, true)
	if err != nil {
		return err
	}

	if !isSecret {
		return c.Client.List(ctx, list, opts...)
	}

	// resolve the options once, so the checked namespace is the one that is used
	listOpts := listOptions(opts)
	if listOpts.Namespace != "" {
		if err := c.scope.check(listOpts.Namespace); err != nil {
			return err
		}
	}

	return c.cache.List(ctx, list, listOpts)
}

func (c *secretScopedClient) checkWrite(obj ctrlruntimeclient.Object) error {
	isSecret, err := c.scope.isSecret(obj, false)
	if err != nil {
		return err
	}

	if isSecret {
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
	isSecret, err := c.scope.isSecret(obj, false)
	if err != nil {
		return err
	}

	if !isSecret {
		return c.Client.DeleteAllOf(ctx, obj, opts...)
	}

	// resolve the options once, so the checked namespace is the one that is used
	deleteOpts := &ctrlruntimeclient.DeleteAllOfOptions{}
	deleteOpts.ApplyOptions(opts)

	if err := c.scope.check(deleteOpts.Namespace); err != nil {
		return err
	}

	return c.Client.DeleteAllOf(ctx, obj, deleteOpts)
}

// Apply checks server-side apply configurations like the other writes. The Agent applies
// unstructured objects; typed apply configurations are checked through their kind and namespace.
func (c *secretScopedClient) Apply(ctx context.Context, obj runtime.ApplyConfiguration, opts ...ctrlruntimeclient.ApplyOption) error {
	if err := c.scope.checkApply(obj); err != nil {
		return err
	}

	return c.Client.Apply(ctx, obj, opts...)
}

// checkApply checks the namespace of an apply configuration for Secrets. It finds the kind like
// the client does: through the scheme for a runtime.Object (this includes unstructured
// configurations), otherwise through the apiVersion and kind fields. A configuration that it
// cannot resolve is refused.
func (s *secretScope) checkApply(obj runtime.ApplyConfiguration) error {
	var (
		gvk       schema.GroupVersionKind
		namespace string
	)

	switch ac := obj.(type) {
	case runtime.Object:
		var err error

		gvk, err = apiutil.GVKForObject(ac, s.scheme)
		if err != nil {
			return err
		}

		accessor, err := meta.Accessor(ac)
		if err != nil {
			return err
		}

		namespace = accessor.GetNamespace()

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

		gv, err := schema.ParseGroupVersion(deref(ac.GetAPIVersion()))
		if err != nil {
			return err
		}

		gvk = gv.WithKind(deref(ac.GetKind()))
		namespace = deref(ac.GetNamespace())

	default:
		return fmt.Errorf("cannot check the target of apply configuration %T against --secret-namespaces", obj)
	}

	isSecret, err := s.isSecretKind(gvk, false)
	if err != nil {
		return err
	}

	if isSecret {
		return s.check(namespace)
	}

	return nil
}

// Status and SubResource return clients that apply the same namespace check to the parent
// object. Secrets have no subresources today, so this only keeps the guarantee complete.
func (c *secretScopedClient) Status() ctrlruntimeclient.SubResourceWriter {
	return &secretScopedSubResourceWriter{writer: c.Client.Status(), client: c, name: "status"}
}

func (c *secretScopedClient) SubResource(subResource string) ctrlruntimeclient.SubResourceClient {
	inner := c.Client.SubResource(subResource)
	return &secretScopedSubResource{
		secretScopedSubResourceWriter: secretScopedSubResourceWriter{writer: inner, client: c, name: subResource},
		reader:                        inner,
	}
}

// secretScopedSubResourceWriter checks the parent object of subresource writes.
type secretScopedSubResourceWriter struct {
	writer ctrlruntimeclient.SubResourceWriter
	client *secretScopedClient
	name   string
}

// checkName refuses the subresource "secrets": the request path <parent>/<name>/secrets of a
// Namespace parent is the Secret collection of that namespace.
func (s *secretScopedSubResourceWriter) checkName() error {
	if s.name == "secrets" {
		return fmt.Errorf("subresource %q: %w", s.name, errSecretSubResource)
	}

	return nil
}

// checkParent checks the subresource name and the parent object.
func (s *secretScopedSubResourceWriter) checkParent(obj ctrlruntimeclient.Object) error {
	if err := s.checkName(); err != nil {
		return err
	}

	return s.client.checkWrite(obj)
}

// secretScopedSubResource adds the checked subresource read.
type secretScopedSubResource struct {
	secretScopedSubResourceWriter
	reader ctrlruntimeclient.SubResourceReader
}

func (s *secretScopedSubResource) Get(ctx context.Context, obj ctrlruntimeclient.Object, subResource ctrlruntimeclient.Object, opts ...ctrlruntimeclient.SubResourceGetOption) error {
	if err := s.checkParent(obj); err != nil {
		return err
	}

	return s.reader.Get(ctx, obj, subResource, opts...)
}

func (s *secretScopedSubResourceWriter) Create(ctx context.Context, obj ctrlruntimeclient.Object, subResource ctrlruntimeclient.Object, opts ...ctrlruntimeclient.SubResourceCreateOption) error {
	if err := s.checkParent(obj); err != nil {
		return err
	}

	return s.writer.Create(ctx, obj, subResource, opts...)
}

func (s *secretScopedSubResourceWriter) Update(ctx context.Context, obj ctrlruntimeclient.Object, opts ...ctrlruntimeclient.SubResourceUpdateOption) error {
	if err := s.checkParent(obj); err != nil {
		return err
	}

	return s.writer.Update(ctx, obj, opts...)
}

func (s *secretScopedSubResourceWriter) Patch(ctx context.Context, obj ctrlruntimeclient.Object, patch ctrlruntimeclient.Patch, opts ...ctrlruntimeclient.SubResourcePatchOption) error {
	if err := s.checkParent(obj); err != nil {
		return err
	}

	return s.writer.Patch(ctx, obj, patch, opts...)
}

func (s *secretScopedSubResourceWriter) Apply(ctx context.Context, obj runtime.ApplyConfiguration, opts ...ctrlruntimeclient.SubResourceApplyOption) error {
	if err := s.checkName(); err != nil {
		return err
	}

	if err := s.client.scope.checkApply(obj); err != nil {
		return err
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
	isSecret, err := r.scope.isSecret(obj, false)
	if err != nil {
		return err
	}

	if isSecret {
		if err := r.scope.check(key.Namespace); err != nil {
			return err
		}
	}

	return r.Reader.Get(ctx, key, obj, opts...)
}

func (r *secretScopedReader) List(ctx context.Context, list ctrlruntimeclient.ObjectList, opts ...ctrlruntimeclient.ListOption) error {
	isSecret, err := r.scope.isSecret(list, true)
	if err != nil {
		return err
	}

	if !isSecret {
		return r.Reader.List(ctx, list, opts...)
	}

	// resolve the options once, so the checked namespace is the one that is used
	listOpts := listOptions(opts)
	if listOpts.Namespace != "" {
		if err := r.scope.check(listOpts.Namespace); err != nil {
			return err
		}

		return r.Reader.List(ctx, list, listOpts)
	}

	// Each namespace is a separate request, so a page of one request is not a page of the result.
	if listOpts.Limit > 0 || listOpts.Continue != "" {
		return errors.New("a paginated List of Secrets needs a namespace when --secret-namespaces is set")
	}

	var items []runtime.Object
	for _, namespace := range sets.List(r.scope.namespaces) {
		part, ok := list.DeepCopyObject().(ctrlruntimeclient.ObjectList)
		if !ok {
			return fmt.Errorf("cannot copy %T", list)
		}

		namespaceOpts := *listOpts
		namespaceOpts.Namespace = namespace

		if err := r.Reader.List(ctx, part, &namespaceOpts); err != nil {
			return err
		}

		partItems, err := meta.ExtractList(part)
		if err != nil {
			return err
		}

		items = append(items, partItems...)
	}

	if err := meta.SetList(list, items); err != nil {
		return err
	}

	// the result spans several requests, so no request's list metadata applies to it
	listMeta, err := meta.ListAccessor(list)
	if err != nil {
		return err
	}

	listMeta.SetContinue("")
	listMeta.SetRemainingItemCount(nil)
	listMeta.SetResourceVersion("")

	return nil
}

// secretScopedManager hands out a client and an API reader that respect --secret-namespaces.
type secretScopedManager struct {
	manager.Manager
	client    ctrlruntimeclient.Client
	apiReader ctrlruntimeclient.Reader
}

func newSecretScopedManager(mgr manager.Manager, namespaces sets.Set[string]) manager.Manager {
	scope := &secretScope{namespaces: namespaces, scheme: mgr.GetScheme(), mapper: mgr.GetRESTMapper()}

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
