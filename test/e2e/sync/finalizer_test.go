//go:build e2e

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
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"

	"github.com/kcp-dev/api-syncagent/internal/crypto"
	syncagentv1alpha1 "github.com/kcp-dev/api-syncagent/sdk/apis/syncagent/v1alpha1"
	"github.com/kcp-dev/api-syncagent/test/utils"

	"github.com/kcp-dev/logicalcluster/v3"
	kcpapisv1alpha1 "github.com/kcp-dev/sdk/apis/apis/v1alpha1"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	ctrlruntime "sigs.k8s.io/controller-runtime"
	ctrlruntimeclient "sigs.k8s.io/controller-runtime/pkg/client"
)

func agentFinalizer(agentName string) string {
	return "syncagent.kcp.io/cleanup-" + crypto.ShortHash(agentName)
}

func TestDeletePrimaryWithRelatedResourceOwnedByAnotherAgent(t *testing.T) {
	const (
		initechAPIExportName  = "initech.example.com"
		initroidAPIExportName = "initroid.example.com"
		workspacePrefix       = "delete-primary-foreign-related"
	)

	ctrlruntime.SetLogger(logr.Discard())

	ctx := t.Context()

	initechOrgWorkspace := workspacePrefix + "-initech"
	initroidOrgWorkspace := workspacePrefix + "-initroid"

	initechOrgKubconfig := utils.CreateOrganization(t, ctx, initechOrgWorkspace, initechAPIExportName)
	initroidOrgKubconfig := utils.CreateOrganization(t, ctx, initroidOrgWorkspace, initroidAPIExportName)

	kcpClusterClient := utils.GetKcpAdminClusterClient(t)
	initroidClient := kcpClusterClient.Cluster(logicalcluster.NewPath("root").Join(initroidOrgWorkspace))

	initroidAPIExport := &kcpapisv1alpha1.APIExport{}
	if err := initroidClient.Get(ctx, types.NamespacedName{Name: initroidAPIExportName}, initroidAPIExport); err != nil {
		t.Fatalf("Failed to find Initroid APIExport: %v", err)
	}

	initechOrg := logicalcluster.NewPath("root").Join(initechOrgWorkspace)
	for _, team := range []string{"team-1", "team-2"} {
		utils.BindToAPIExport(t, ctx, kcpClusterClient.Cluster(initechOrg.Join(team)), initroidAPIExport)
	}

	envtestKubeconfig, envtestClient, _ := utils.RunEnvtest(t, []string{
		"test/crds/crontab.yaml",
		"test/crds/backup.yaml",
	})

	t.Log("Publishing CRDs…")
	prCrontabs := &syncagentv1alpha1.PublishedResource{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "publish-crontabs",
			Labels: map[string]string{"agent": "initech"},
		},
		Spec: syncagentv1alpha1.PublishedResourceSpec{
			Resource: syncagentv1alpha1.SourceResourceDescriptor{
				APIGroup: "example.com",
				Version:  "v1",
				Kind:     "CronTab",
			},
			Naming: &syncagentv1alpha1.ResourceNaming{
				Name:      "{{ .Object.metadata.name }}",
				Namespace: "synced-{{ .Object.metadata.namespace }}",
			},
			Projection: &syncagentv1alpha1.ResourceProjection{
				Group: initechAPIExportName,
			},
			Related: []syncagentv1alpha1.RelatedResourceSpec{{
				Identifier:   "backup",
				Origin:       syncagentv1alpha1.RelatedResourceOriginKcp,
				Resource:     "backups",
				Group:        initroidAPIExportName,
				Version:      "v1",
				IdentityHash: initroidAPIExport.Status.IdentityHash,
				Projection: &syncagentv1alpha1.RelatedResourceProjection{
					Group: "eksempel.no",
				},
				Object: syncagentv1alpha1.RelatedResourceObject{
					RelatedResourceObjectSpec: syncagentv1alpha1.RelatedResourceObjectSpec{
						Template: &syncagentv1alpha1.TemplateExpression{
							Template: "my-backup",
						},
					},
				},
			}},
		},
	}

	if err := envtestClient.Create(ctx, prCrontabs); err != nil {
		t.Fatalf("Failed to create PublishedResource: %v", err)
	}

	prBackups := &syncagentv1alpha1.PublishedResource{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "publish-backups",
			Labels: map[string]string{"agent": "initroid"},
		},
		Spec: syncagentv1alpha1.PublishedResourceSpec{
			Resource: syncagentv1alpha1.SourceResourceDescriptor{
				APIGroup: "eksempel.no",
				Version:  "v1",
				Kind:     "Backup",
			},
			Naming: &syncagentv1alpha1.ResourceNaming{
				Name:      "{{ .Object.metadata.name }}",
				Namespace: "initroid-{{ .Object.metadata.namespace }}",
			},
			Projection: &syncagentv1alpha1.ResourceProjection{
				Group: initroidAPIExportName,
			},
		},
	}

	if err := envtestClient.Create(ctx, prBackups); err != nil {
		t.Fatalf("Failed to create PublishedResource: %v", err)
	}

	utils.RunAgent(ctx, t, "initech", initechOrgKubconfig, envtestKubeconfig, initechAPIExportName, "agent=initech")
	utils.RunAgent(ctx, t, "initroid", initroidOrgKubconfig, envtestKubeconfig, initroidAPIExportName, "agent=initroid")

	for orgWs, gvk := range map[string]schema.GroupVersionKind{
		initechOrgWorkspace:  {Group: initechAPIExportName, Version: "v1", Kind: "CronTab"},
		initroidOrgWorkspace: {Group: initroidAPIExportName, Version: "v1", Kind: "Backup"},
	} {
		utils.WaitForBoundAPI(t, ctx, kcpClusterClient.Cluster(logicalcluster.NewPath("root").Join(orgWs).Join("team-1")), gvk)
	}

	initechClient := kcpClusterClient.Cluster(initechOrg)

	initechAPIExport := &kcpapisv1alpha1.APIExport{}
	if err := initechClient.Get(ctx, types.NamespacedName{Name: initechAPIExportName}, initechAPIExport); err != nil {
		t.Fatalf("Failed to find Initech APIExport: %v", err)
	}

	for _, team := range []string{"team-1", "team-2"} {
		utils.AcceptAllPermissionClaims(t, ctx, kcpClusterClient.Cluster(initechOrg.Join(team)), initechAPIExport)
	}

	teamClient := kcpClusterClient.Cluster(initechOrg.Join("team-1"))

	t.Log("Creating Backup and CronTab in kcp…")

	backup := &unstructured.Unstructured{}
	backup.SetAPIVersion(initroidAPIExportName + "/v1")
	backup.SetKind("Backup")
	backup.SetName("my-backup")
	backup.SetNamespace("default")
	if err := unstructured.SetNestedField(backup.Object, "everything", "spec", "source"); err != nil {
		t.Fatalf("Failed to set source: %v", err)
	}

	if err := teamClient.Create(ctx, backup); err != nil {
		t.Fatalf("Failed to create Backup in kcp: %v", err)
	}

	crontab := &unstructured.Unstructured{}
	crontab.SetAPIVersion(initechAPIExportName + "/v1")
	crontab.SetKind("CronTab")
	crontab.SetName("my-crontab")
	crontab.SetNamespace("default")
	if err := unstructured.SetNestedField(crontab.Object, "* * *", "spec", "cronSpec"); err != nil {
		t.Fatalf("Failed to set cronSpec: %v", err)
	}

	if err := teamClient.Create(ctx, crontab); err != nil {
		t.Fatalf("Failed to create CronTab in kcp: %v", err)
	}

	backupKey := ctrlruntimeclient.ObjectKeyFromObject(backup)
	relatedCopyKey := types.NamespacedName{Namespace: "synced-default", Name: "my-backup"}
	primaryCopyKey := types.NamespacedName{Namespace: "initroid-default", Name: "my-backup"}

	t.Log("Waiting for both agents to sync the Backup…")
	waitForBackupFinalizers(t, ctx, teamClient, backupKey, []string{agentFinalizer("initech"), agentFinalizer("initroid")}, nil)
	waitForLocalBackup(t, ctx, envtestClient, relatedCopyKey, true)
	waitForLocalBackup(t, ctx, envtestClient, primaryCopyKey, true)

	t.Log("Deleting CronTab in kcp…")
	if err := teamClient.Delete(ctx, crontab); err != nil {
		t.Fatalf("Failed to delete CronTab: %v", err)
	}

	err := wait.PollUntilContextTimeout(ctx, 500*time.Millisecond, 60*time.Second, false, func(ctx context.Context) (done bool, err error) {
		return apierrors.IsNotFound(teamClient.Get(ctx, ctrlruntimeclient.ObjectKeyFromObject(crontab), crontab.DeepCopy())), nil
	})
	if err != nil {
		t.Fatalf("CronTab was not deleted: %v", err)
	}

	waitForLocalBackup(t, ctx, envtestClient, relatedCopyKey, false)
	waitForBackupFinalizers(t, ctx, teamClient, backupKey, []string{agentFinalizer("initroid")}, []string{agentFinalizer("initech")})
	waitForLocalBackup(t, ctx, envtestClient, primaryCopyKey, true)

	t.Log("Deleting Backup in kcp…")
	if err := teamClient.Delete(ctx, backup); err != nil {
		t.Fatalf("Failed to delete Backup: %v", err)
	}

	err = wait.PollUntilContextTimeout(ctx, 500*time.Millisecond, 60*time.Second, false, func(ctx context.Context) (done bool, err error) {
		return apierrors.IsNotFound(teamClient.Get(ctx, backupKey, backup.DeepCopy())), nil
	})
	if err != nil {
		t.Fatalf("Backup was not deleted: %v", err)
	}

	waitForLocalBackup(t, ctx, envtestClient, primaryCopyKey, false)
}

func waitForBackupFinalizers(t *testing.T, ctx context.Context, client ctrlruntimeclient.Client, key types.NamespacedName, present, absent []string) {
	t.Helper()

	err := wait.PollUntilContextTimeout(ctx, 500*time.Millisecond, 60*time.Second, false, func(ctx context.Context) (done bool, err error) {
		backup := &unstructured.Unstructured{}
		backup.SetAPIVersion("initroid.example.com/v1")
		backup.SetKind("Backup")

		if err := client.Get(ctx, key, backup); err != nil {
			return false, nil
		}

		finalizers := backup.GetFinalizers()
		for _, f := range present {
			if !slices.Contains(finalizers, f) {
				return false, nil
			}
		}

		for _, f := range absent {
			if slices.Contains(finalizers, f) {
				return false, nil
			}
		}

		return true, nil
	})
	if err != nil {
		t.Fatalf("Backup in kcp never had finalizers %v without %v: %v", present, absent, err)
	}
}

func waitForLocalBackup(t *testing.T, ctx context.Context, client ctrlruntimeclient.Client, key types.NamespacedName, exists bool) {
	t.Helper()

	err := wait.PollUntilContextTimeout(ctx, 500*time.Millisecond, 60*time.Second, false, func(ctx context.Context) (done bool, err error) {
		backup := &unstructured.Unstructured{}
		backup.SetAPIVersion("eksempel.no/v1")
		backup.SetKind("Backup")

		err = client.Get(ctx, key, backup)
		if exists {
			return err == nil, nil
		}

		return apierrors.IsNotFound(err), nil
	})
	if err != nil {
		t.Fatalf("Local Backup %v did not reach exists=%v: %v", key, exists, err)
	}
}

func TestDeletePrimaryWithSharedRelatedKcpResource(t *testing.T) {
	const apiExportName = "kcp.example.com"

	ctrlruntime.SetLogger(logr.Discard())

	ctx := t.Context()

	orgKubconfig := utils.CreateOrganization(t, ctx, "delete-primary-shared-related-kcp", apiExportName)

	envtestKubeconfig, envtestClient, _ := utils.RunEnvtest(t, []string{
		"test/crds/crontab.yaml",
	})

	t.Log("Publishing CRDs…")
	prCrontabs := &syncagentv1alpha1.PublishedResource{
		ObjectMeta: metav1.ObjectMeta{
			Name: "publish-crontabs",
		},
		Spec: syncagentv1alpha1.PublishedResourceSpec{
			Resource: syncagentv1alpha1.SourceResourceDescriptor{
				APIGroup: "example.com",
				Version:  "v1",
				Kind:     "CronTab",
			},
			Naming: &syncagentv1alpha1.ResourceNaming{
				Name:      "{{ .Object.metadata.name }}",
				Namespace: "synced-{{ .Object.metadata.namespace }}",
			},
			Projection: &syncagentv1alpha1.ResourceProjection{
				Group: apiExportName,
			},
			Related: []syncagentv1alpha1.RelatedResourceSpec{{
				Identifier: "credentials",
				Origin:     syncagentv1alpha1.RelatedResourceOriginKcp,
				Kind:       "Secret",
				Object: syncagentv1alpha1.RelatedResourceObject{
					RelatedResourceObjectSpec: syncagentv1alpha1.RelatedResourceObjectSpec{
						Template: &syncagentv1alpha1.TemplateExpression{
							Template: "my-credentials",
						},
					},
				},
			}},
		},
	}

	if err := envtestClient.Create(ctx, prCrontabs); err != nil {
		t.Fatalf("Failed to create PublishedResource: %v", err)
	}

	utils.RunAgent(ctx, t, "bob", orgKubconfig, envtestKubeconfig, apiExportName, "")

	kcpClusterClient := utils.GetKcpAdminClusterClient(t)
	teamClient := kcpClusterClient.Cluster(logicalcluster.NewPath("root").Join("delete-primary-shared-related-kcp").Join("team-1"))

	utils.WaitForBoundAPI(t, ctx, teamClient, schema.GroupVersionKind{
		Group:   apiExportName,
		Version: "v1",
		Kind:    "CronTab",
	})

	t.Log("Creating Secret and two CronTabs in kcp…")

	kcpSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-credentials",
			Namespace: "default",
		},
		Data: map[string][]byte{
			"password": []byte("hunter2"),
		},
	}

	if err := teamClient.Create(ctx, kcpSecret); err != nil {
		t.Fatalf("Failed to create Secret in kcp: %v", err)
	}

	crontabs := []*unstructured.Unstructured{}
	for _, name := range []string{"crontab-a", "crontab-b"} {
		crontab := &unstructured.Unstructured{}
		crontab.SetAPIVersion(apiExportName + "/v1")
		crontab.SetKind("CronTab")
		crontab.SetName(name)
		crontab.SetNamespace("default")
		if err := unstructured.SetNestedField(crontab.Object, "* * *", "spec", "cronSpec"); err != nil {
			t.Fatalf("Failed to set cronSpec: %v", err)
		}

		if err := teamClient.Create(ctx, crontab); err != nil {
			t.Fatalf("Failed to create CronTab in kcp: %v", err)
		}

		crontabs = append(crontabs, crontab)
	}

	secretKey := ctrlruntimeclient.ObjectKeyFromObject(kcpSecret)
	localSecretKey := types.NamespacedName{Namespace: "synced-default", Name: "my-credentials"}

	t.Log("Waiting for the shared Secret copy to be owned by both CronTabs…")
	waitForRelatedOwners(t, ctx, envtestClient, localSecretKey, 2)
	waitForSecretFinalizer(t, ctx, teamClient, secretKey, true)

	t.Log("Deleting the first CronTab…")
	deleteAndWait(t, ctx, teamClient, crontabs[0])

	waitForRelatedOwners(t, ctx, envtestClient, localSecretKey, 1)
	waitForSecretFinalizer(t, ctx, teamClient, secretKey, true)

	t.Log("Deleting the second CronTab…")
	deleteAndWait(t, ctx, teamClient, crontabs[1])

	err := wait.PollUntilContextTimeout(ctx, 500*time.Millisecond, 60*time.Second, false, func(ctx context.Context) (done bool, err error) {
		return apierrors.IsNotFound(envtestClient.Get(ctx, localSecretKey, &corev1.Secret{})), nil
	})
	if err != nil {
		t.Fatalf("Local Secret copy was not deleted after the last CronTab was deleted: %v", err)
	}

	waitForSecretFinalizer(t, ctx, teamClient, secretKey, false)
}

func waitForRelatedOwners(t *testing.T, ctx context.Context, client ctrlruntimeclient.Client, key types.NamespacedName, expected int) {
	t.Helper()

	err := wait.PollUntilContextTimeout(ctx, 500*time.Millisecond, 60*time.Second, false, func(ctx context.Context) (done bool, err error) {
		secret := &corev1.Secret{}
		if err := client.Get(ctx, key, secret); err != nil {
			return false, nil
		}

		owners := 0
		for label := range secret.Labels {
			if strings.HasPrefix(label, "syncagent.kcp.io/related-owner-") {
				owners++
			}
		}

		return owners == expected, nil
	})
	if err != nil {
		t.Fatalf("Local Secret %v never had %d related owners: %v", key, expected, err)
	}
}

func waitForSecretFinalizer(t *testing.T, ctx context.Context, client ctrlruntimeclient.Client, key types.NamespacedName, expected bool) {
	t.Helper()

	err := wait.PollUntilContextTimeout(ctx, 500*time.Millisecond, 60*time.Second, false, func(ctx context.Context) (done bool, err error) {
		secret := &corev1.Secret{}
		if err := client.Get(ctx, key, secret); err != nil {
			return apierrors.IsNotFound(err) && !expected, nil
		}

		return slices.Contains(secret.Finalizers, agentFinalizer("bob")) == expected, nil
	})
	if err != nil {
		t.Fatalf("Secret %v in kcp never reached finalizer present=%v: %v", key, expected, err)
	}
}

func deleteAndWait(t *testing.T, ctx context.Context, client ctrlruntimeclient.Client, obj *unstructured.Unstructured) {
	t.Helper()

	if err := client.Delete(ctx, obj); err != nil {
		t.Fatalf("Failed to delete %s: %v", obj.GetName(), err)
	}

	err := wait.PollUntilContextTimeout(ctx, 500*time.Millisecond, 60*time.Second, false, func(ctx context.Context) (done bool, err error) {
		return apierrors.IsNotFound(client.Get(ctx, ctrlruntimeclient.ObjectKeyFromObject(obj), obj.DeepCopy())), nil
	})
	if err != nil {
		t.Fatalf("%s was not deleted: %v", obj.GetName(), err)
	}
}
