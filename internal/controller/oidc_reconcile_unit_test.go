/*
Copyright 2026 Red Hat, Inc.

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
package controllers

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	irv1alpha1 "github.com/konflux-ci/image-controller/api/konflux/v1alpha1"
	imagerepositoryv1alpha1 "github.com/konflux-ci/image-controller/api/v1alpha1"
	"github.com/konflux-ci/image-controller/pkg/quay"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestReconcileOIDCFederation(t *testing.T) {
	const (
		ns          = "tenant"
		component   = "comp"
		application = "app"
		issuerA     = "https://oidc.a.example"
		issuerB     = "https://oidc.b.example"
	)
	repoPath := ns + "/" + component

	newIR := func(previous []string) *irv1alpha1.ImageRepository {
		return &irv1alpha1.ImageRepository{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "ir-" + component,
				Namespace: ns,
				Labels: map[string]string{
					ComponentNameLabelName:   component,
					ApplicationNameLabelName: application,
				},
			},
			Spec: irv1alpha1.ImageRepositorySpec{
				Image: irv1alpha1.ImageParameters{Name: repoPath},
			},
			Status: irv1alpha1.ImageRepositoryStatus{
				Credentials: irv1alpha1.CredentialsStatus{OIDCIssuers: previous},
				Image:       irv1alpha1.ImageStatus{URL: "quay.io/org/" + repoPath},
			},
		}
	}

	identities := []OIDCIdentity{{
		Issuer:                         issuerA,
		SubjectTemplate:                "system:serviceaccount:{{.Namespace}}:{{.ServiceAccount}}",
		IntegrationTestSubjectTemplate: "system:serviceaccount:{{.Namespace}}:integration-test-{{.Application}}",
		Audiences:                      []string{"quay.example.com"},
	}, {
		Issuer:          issuerB,
		SubjectTemplate: "system:serviceaccount:{{.Namespace}}:{{.ServiceAccount}}",
		Audiences:       []string{"quay.example.com"},
	}}

	t.Run("no identities and no previous issuers is a no-op", func(t *testing.T) {
		quay.ResetTestQuayClient()
		var created []string
		quay.CreateRobotAccountFunc = func(organization, robotName string) (*quay.RobotAccount, error) {
			created = append(created, robotName)
			return &quay.RobotAccount{Name: robotName, Token: "t"}, nil
		}
		r := oidcTestReconciler(nil)
		ir := newIR(nil)
		if err := r.reconcileOIDCFederation(context.Background(), ir); err != nil {
			t.Fatal(err)
		}
		if len(created) != 0 {
			t.Fatalf("created robots = %v", created)
		}
		if ir.Status.Credentials.OIDCIssuers != nil {
			t.Fatalf("issuers = %v", ir.Status.Credentials.OIDCIssuers)
		}
	})

	t.Run("applies per-issuer push pull and application robots", func(t *testing.T) {
		quay.ResetTestQuayClient()
		quayNoExistingRobot()
		var created []string
		var replaced []string
		quay.CreateRobotAccountFunc = func(organization, robotName string) (*quay.RobotAccount, error) {
			created = append(created, robotName)
			return &quay.RobotAccount{Name: robotName, Token: "t"}, nil
		}
		quay.ReplaceRobotFederationFunc = func(organization, robotName string, entries []quay.RobotFederationConfig) error {
			replaced = append(replaced, robotName)
			if len(entries) == 0 {
				t.Fatalf("robot %s got empty federation", robotName)
			}
			return nil
		}

		settings := &OIDCSettings{}
		settings.SetIdentities(identities)
		r := oidcTestReconciler(settings)
		ir := newIR(nil)
		if err := r.reconcileOIDCFederation(context.Background(), ir); err != nil {
			t.Fatal(err)
		}

		wantPushA := federatedRobotShortName(repoPath, issuerA, false)
		wantPullA := federatedRobotShortName(repoPath, issuerA, true)
		wantPushB := federatedRobotShortName(repoPath, issuerB, false)
		wantPullB := federatedRobotShortName(repoPath, issuerB, true)
		wantAppA := federatedRobotShortName(applicationPullRobotScope(ns, application), issuerA, true)
		for _, want := range []string{wantPushA, wantPullA, wantPushB, wantPullB, wantAppA} {
			if !slices.Contains(created, want) {
				t.Fatalf("created %v missing %s", created, want)
			}
			if !slices.Contains(replaced, want) {
				t.Fatalf("replaced %v missing %s", replaced, want)
			}
		}
		if !slices.Contains(created, wantAppA) {
			t.Fatal("application pull robot for issuer A missing")
		}
		if slices.Contains(created, federatedRobotShortName(applicationPullRobotScope(ns, application), issuerB, true)) {
			t.Fatal("issuer B has no integration template and must not create an app pull robot")
		}
		if got := ir.Status.Credentials.OIDCIssuers; !slices.Equal(got, []string{issuerA, issuerB}) {
			t.Fatalf("OIDCIssuers = %v", got)
		}
		if ir.Status.Credentials.OIDCMessage != "" {
			t.Fatalf("OIDCMessage = %q", ir.Status.Credentials.OIDCMessage)
		}
	})

	t.Run("removing all identities deletes previous issuer robots", func(t *testing.T) {
		quay.ResetTestQuayClient()
		var deleted []string
		quay.DeleteRobotAccountFunc = func(organization, robotName string) (bool, error) {
			deleted = append(deleted, robotName)
			return true, nil
		}
		wantDeleted := []string{
			federatedRobotShortName(repoPath, issuerA, false),
			federatedRobotShortName(repoPath, issuerA, true),
			federatedRobotShortName(applicationPullRobotScope(ns, application), issuerA, true),
			federatedRobotShortName(repoPath, issuerB, false),
			federatedRobotShortName(repoPath, issuerB, true),
			federatedRobotShortName(applicationPullRobotScope(ns, application), issuerB, true),
		}
		quayFederatedGrants(wantDeleted...)
		r := oidcTestReconciler(&OIDCSettings{})
		ir := newIR(nil)
		if err := r.reconcileOIDCFederation(context.Background(), ir); err != nil {
			t.Fatal(err)
		}
		for _, want := range wantDeleted {
			if !slices.Contains(deleted, want) {
				t.Fatalf("deleted %v missing %s", deleted, want)
			}
		}
		if ir.Status.Credentials.OIDCIssuers != nil {
			t.Fatalf("OIDCIssuers = %v", ir.Status.Credentials.OIDCIssuers)
		}
	})

	t.Run("records oidc-message when component subject cannot render", func(t *testing.T) {
		quay.ResetTestQuayClient()
		settings := &OIDCSettings{}
		settings.SetIdentities([]OIDCIdentity{{
			Issuer:          issuerA,
			SubjectTemplate: "system:serviceaccount:{{.Namespace}}:{{.ServiceAccount}}",
			Audiences:       []string{"quay.example.com"},
		}})
		r := oidcTestReconciler(settings)
		ir := &irv1alpha1.ImageRepository{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "ir-nolink",
				Namespace: ns,
			},
			Spec: irv1alpha1.ImageRepositorySpec{
				Image: irv1alpha1.ImageParameters{Name: ns + "/nolink"},
			},
		}
		if err := r.reconcileOIDCFederation(context.Background(), ir); err != nil {
			t.Fatal(err)
		}
		if ir.Status.Credentials.OIDCIssuers != nil {
			t.Fatalf("OIDCIssuers = %v, want nil when no subject applied", ir.Status.Credentials.OIDCIssuers)
		}
		if ir.Status.Credentials.OIDCMessage == "" {
			t.Fatal("expected oidc-message for skipped subject")
		}
	})

	t.Run("nil OIDC settings is a no-op", func(t *testing.T) {
		quay.ResetTestQuayClient()
		r := &ImageRepositoryReconciler{
			QuayClient:       quay.TestQuayClient{},
			QuayOrganization: "org",
			QuayHost:         "quay.io",
		}
		ir := newIR(nil)
		if err := r.reconcileOIDCFederation(context.Background(), ir); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("propagates ensureFederatedRobot errors", func(t *testing.T) {
		quay.ResetTestQuayClient()
		quayNoExistingRobot()
		quay.CreateRobotAccountFunc = func(organization, robotName string) (*quay.RobotAccount, error) {
			return nil, fmt.Errorf("ensure boom")
		}
		settings := &OIDCSettings{}
		settings.SetIdentities(identities[:1])
		r := oidcTestReconciler(settings)
		ir := newIR(nil)
		err := r.reconcileOIDCFederation(context.Background(), ir)
		if err == nil || !strings.Contains(err.Error(), "ensure boom") {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("revokes an obsolete grant when replacement federation fails", func(t *testing.T) {
		quay.ResetTestQuayClient()
		quayNoExistingRobot()
		var deleted []string
		quay.DeleteRobotAccountFunc = func(organization, robotName string) (bool, error) {
			deleted = append(deleted, robotName)
			return true, nil
		}
		quay.CreateRobotAccountFunc = func(organization, robotName string) (*quay.RobotAccount, error) {
			return nil, fmt.Errorf("ensure boom")
		}
		stale := federatedRobotShortName(repoPath, issuerB, false)
		quayFederatedGrants(stale)
		settings := &OIDCSettings{}
		settings.SetIdentities(identities[:1])
		r := oidcTestReconciler(settings)
		ir := newIR(nil)
		err := r.reconcileOIDCFederation(context.Background(), ir)
		if err == nil || !strings.Contains(err.Error(), "ensure boom") {
			t.Fatalf("err = %v", err)
		}
		if !slices.Contains(deleted, stale) {
			t.Fatalf("deleted %v missing %s", deleted, stale)
		}
	})

	t.Run("deletes issuers removed from applied set", func(t *testing.T) {
		quay.ResetTestQuayClient()
		quayNoExistingRobot()
		var deleted []string
		quay.DeleteRobotAccountFunc = func(organization, robotName string) (bool, error) {
			deleted = append(deleted, robotName)
			return true, nil
		}
		quay.CreateRobotAccountFunc = func(organization, robotName string) (*quay.RobotAccount, error) {
			return &quay.RobotAccount{Name: robotName, Token: "t"}, nil
		}
		settings := &OIDCSettings{}
		settings.SetIdentities(identities[:1])
		quayFederatedGrants(
			federatedRobotShortName(repoPath, issuerB, false),
			federatedRobotShortName(repoPath, issuerB, true),
			federatedRobotShortName(applicationPullRobotScope(ns, application), issuerB, true),
		)
		r := oidcTestReconciler(settings)
		ir := newIR(nil)
		if err := r.reconcileOIDCFederation(context.Background(), ir); err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(deleted, federatedRobotShortName(repoPath, issuerB, false)) {
			t.Fatalf("expected issuer B push robot deletion, deleted=%v", deleted)
		}
		if got := ir.Status.Credentials.OIDCIssuers; !slices.Equal(got, []string{issuerA}) {
			t.Fatalf("OIDCIssuers = %v", got)
		}
	})

	t.Run("drops repository robots when only the integration subject remains", func(t *testing.T) {
		quay.ResetTestQuayClient()
		var deleted []string
		quay.DeleteRobotAccountFunc = func(organization, robotName string) (bool, error) {
			deleted = append(deleted, robotName)
			return true, nil
		}
		settings := &OIDCSettings{}
		settings.SetIdentities([]OIDCIdentity{{
			Issuer:                         issuerA,
			IntegrationTestSubjectTemplate: "system:serviceaccount:{{.Namespace}}:integration-test-{{.Application}}",
			Audiences:                      []string{"quay.example.com"},
		}})
		quayFederatedGrants(
			federatedRobotShortName(repoPath, issuerA, false),
			federatedRobotShortName(repoPath, issuerA, true),
		)
		r := oidcTestReconciler(settings)
		ir := newIR(nil)
		if err := r.reconcileOIDCFederation(context.Background(), ir); err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(deleted, federatedRobotShortName(repoPath, issuerA, false)) {
			t.Fatalf("push robot should be removed, deleted=%v", deleted)
		}
		if !slices.Contains(deleted, federatedRobotShortName(repoPath, issuerA, true)) {
			t.Fatalf("pull robot should be removed, deleted=%v", deleted)
		}
		if ir.Status.Credentials.OIDCApplication != application {
			t.Fatalf("OIDCApplication = %q", ir.Status.Credentials.OIDCApplication)
		}
	})

	t.Run("relabel unlinks the previous application robot when it is the last repository", func(t *testing.T) {
		quay.ResetTestQuayClient()
		quayNoExistingRobot()
		var created, deleted, removed []string
		quay.CreateRobotAccountFunc = func(organization, robotName string) (*quay.RobotAccount, error) {
			created = append(created, robotName)
			return &quay.RobotAccount{Name: robotName, Token: "t"}, nil
		}
		quay.DeleteRobotAccountFunc = func(organization, robotName string) (bool, error) {
			deleted = append(deleted, robotName)
			return true, nil
		}
		quay.RemovePermissionsForRepositoryFromAccountFunc = func(organization, imageRepository, accountName string, isRobot bool) error {
			removed = append(removed, accountName)
			return nil
		}
		settings := &OIDCSettings{}
		settings.SetIdentities(identities[:1])
		oldRobot := federatedRobotShortName(applicationPullRobotScope(ns, "old-app"), issuerA, true)
		quayFederatedGrants(oldRobot)
		ir := newIR(nil)
		r := oidcTestReconcilerWithClient(settings, oidcFakeClient(t, ir))
		if err := r.reconcileOIDCFederation(context.Background(), ir); err != nil {
			t.Fatal(err)
		}
		newRobot := federatedRobotShortName(applicationPullRobotScope(ns, application), issuerA, true)
		if slices.Contains(deleted, oldRobot) {
			t.Fatalf("previous application robot account was deleted: %v", deleted)
		}
		if !slices.Contains(removed, oldRobot) {
			t.Fatalf("removed %v missing previous application robot %s", removed, oldRobot)
		}
		if slices.Contains(deleted, newRobot) {
			t.Fatalf("current application robot was deleted: %v", deleted)
		}
		if !slices.Contains(created, newRobot) {
			t.Fatalf("created %v missing current application robot %s", created, newRobot)
		}
		if ir.Status.Credentials.OIDCApplication != application {
			t.Fatalf("OIDCApplication = %q", ir.Status.Credentials.OIDCApplication)
		}
	})

	t.Run("relabel removes the previous application permission when another repository keeps it", func(t *testing.T) {
		quay.ResetTestQuayClient()
		quayNoExistingRobot()
		var deleted, removedPerms []string
		quay.CreateRobotAccountFunc = func(organization, robotName string) (*quay.RobotAccount, error) {
			return &quay.RobotAccount{Name: robotName, Token: "t"}, nil
		}
		quay.DeleteRobotAccountFunc = func(organization, robotName string) (bool, error) {
			deleted = append(deleted, robotName)
			return true, nil
		}
		quay.RemovePermissionsForRepositoryFromAccountFunc = func(organization, imageRepository, accountName string, isRobot bool) error {
			removedPerms = append(removedPerms, accountName)
			return nil
		}
		settings := &OIDCSettings{}
		settings.SetIdentities(identities[:1])
		oldRobot := federatedRobotShortName(applicationPullRobotScope(ns, "old-app"), issuerA, true)
		quayFederatedGrants(oldRobot)
		ir := newIR(nil)
		other := newIR(nil)
		other.Name = "ir-other"
		other.Labels[ApplicationNameLabelName] = "old-app"
		other.Spec.Image.Name = ns + "/other"
		other.Status.Image.URL = "quay.io/org/" + ns + "/other"
		r := oidcTestReconcilerWithClient(settings, oidcFakeClient(t, ir, other))
		if err := r.reconcileOIDCFederation(context.Background(), ir); err != nil {
			t.Fatal(err)
		}
		if slices.Contains(deleted, oldRobot) {
			t.Fatalf("previous application robot should stay for the other repository, deleted=%v", deleted)
		}
		if !slices.Contains(removedPerms, oldRobot) {
			t.Fatalf("expected permission removal for %s, got %v", oldRobot, removedPerms)
		}
		if ir.Status.Credentials.OIDCApplication != application {
			t.Fatalf("OIDCApplication = %q", ir.Status.Credentials.OIDCApplication)
		}
	})

	t.Run("keeps another application's robot on the same Quay path", func(t *testing.T) {
		quay.ResetTestQuayClient()
		quayNoExistingRobot()
		var deleted, removedPerms []string
		quay.CreateRobotAccountFunc = func(organization, robotName string) (*quay.RobotAccount, error) {
			return &quay.RobotAccount{Name: robotName, Token: "t"}, nil
		}
		quay.DeleteRobotAccountFunc = func(organization, robotName string) (bool, error) {
			deleted = append(deleted, robotName)
			return true, nil
		}
		quay.RemovePermissionsForRepositoryFromAccountFunc = func(organization, imageRepository, accountName string, isRobot bool) error {
			removedPerms = append(removedPerms, accountName)
			return nil
		}
		otherRobot := federatedRobotShortName(applicationPullRobotScope(ns, "other-app"), issuerA, true)
		quayFederatedGrants(otherRobot)
		settings := &OIDCSettings{}
		settings.SetIdentities(identities[:1])
		ir := newIR(nil)
		other := newIR(nil)
		other.Name = "ir-other"
		other.Labels[ApplicationNameLabelName] = "other-app"
		other.Finalizers = []string{ImageRepositoryFinalizer}
		r := oidcTestReconcilerWithClient(settings, oidcFakeClient(t, ir, other))
		if err := r.reconcileOIDCFederation(context.Background(), ir); err != nil {
			t.Fatal(err)
		}
		if slices.Contains(deleted, otherRobot) || slices.Contains(removedPerms, otherRobot) {
			t.Fatalf("other application robot was changed, deleted=%v removed=%v", deleted, removedPerms)
		}
	})

	t.Run("leaves a repository robot that has no grant", func(t *testing.T) {
		quay.ResetTestQuayClient()
		quayNoExistingRobot()
		var deleted []string
		listedOrganization := false
		quay.DeleteRobotAccountFunc = func(organization, robotName string) (bool, error) {
			deleted = append(deleted, robotName)
			return true, nil
		}
		quay.CreateRobotAccountFunc = func(organization, robotName string) (*quay.RobotAccount, error) {
			return &quay.RobotAccount{Name: robotName, Token: "t"}, nil
		}
		stale := federatedRobotShortName(repoPath, issuerB, false)
		quay.GetAllRobotAccountsFunc = func(organization string) ([]quay.RobotAccount, error) {
			listedOrganization = true
			return []quay.RobotAccount{{Name: "org+" + stale, Token: "long-lived"}}, nil
		}
		settings := &OIDCSettings{}
		settings.SetIdentities(identities[:1])
		r := oidcTestReconciler(settings)
		ir := newIR(nil)
		if err := r.reconcileOIDCFederation(context.Background(), ir); err != nil {
			t.Fatal(err)
		}
		if listedOrganization {
			t.Fatal("organization robot list was called")
		}
		if slices.Contains(deleted, stale) {
			t.Fatalf("robot without a grant was deleted: %v", deleted)
		}
	})

	t.Run("unlinks an unknown-scope grant without deleting the robot", func(t *testing.T) {
		quay.ResetTestQuayClient()
		quayNoExistingRobot()
		var deleted, removed []string
		quay.DeleteRobotAccountFunc = func(organization, robotName string) (bool, error) {
			deleted = append(deleted, robotName)
			return true, nil
		}
		quay.RemovePermissionsForRepositoryFromAccountFunc = func(organization, imageRepository, accountName string, isRobot bool) error {
			removed = append(removed, accountName)
			return nil
		}
		quay.CreateRobotAccountFunc = func(organization, robotName string) (*quay.RobotAccount, error) {
			return &quay.RobotAccount{Name: robotName, Token: "t"}, nil
		}
		unknown := "k0123456789_0123456789abcdef0123"
		quayFederatedGrants(unknown)
		settings := &OIDCSettings{}
		settings.SetIdentities(identities[:1])
		r := oidcTestReconciler(settings)
		if err := r.reconcileOIDCFederation(context.Background(), newIR(nil)); err != nil {
			t.Fatal(err)
		}
		if slices.Contains(deleted, unknown) {
			t.Fatalf("unknown-scope robot was deleted: %v", deleted)
		}
		if !slices.Contains(removed, unknown) {
			t.Fatalf("removed %v missing %s", removed, unknown)
		}
	})

	t.Run("ignores a foreign organization and a user account", func(t *testing.T) {
		quay.ResetTestQuayClient()
		quayNoExistingRobot()
		var deleted, removed []string
		quay.DeleteRobotAccountFunc = func(organization, robotName string) (bool, error) {
			deleted = append(deleted, robotName)
			return true, nil
		}
		quay.RemovePermissionsForRepositoryFromAccountFunc = func(organization, imageRepository, accountName string, isRobot bool) error {
			removed = append(removed, accountName)
			return nil
		}
		quay.CreateRobotAccountFunc = func(organization, robotName string) (*quay.RobotAccount, error) {
			return &quay.RobotAccount{Name: robotName, Token: "t"}, nil
		}
		foreign := "otherorg+" + federatedRobotShortName(repoPath, issuerB, false)
		user := federatedRobotShortName(repoPath, issuerB, true)
		quay.ListPermissionsForRepositoryFunc = func(organization, imageRepository string) (map[string]quay.UserAccount, error) {
			return map[string]quay.UserAccount{
				foreign: {Name: foreign, IsRobot: true, Role: "read"},
				user:    {Name: user, IsRobot: false, Role: "read"},
			}, nil
		}
		settings := &OIDCSettings{}
		settings.SetIdentities(identities[:1])
		r := oidcTestReconciler(settings)
		if err := r.reconcileOIDCFederation(context.Background(), newIR(nil)); err != nil {
			t.Fatal(err)
		}
		if slices.Contains(deleted, federatedRobotShortName(repoPath, issuerB, false)) || slices.Contains(deleted, user) {
			t.Fatalf("foreign or user principal deleted a robot: %v", deleted)
		}
		if slices.Contains(removed, foreign) || slices.Contains(removed, user) {
			t.Fatalf("foreign or user principal was unlinked: %v", removed)
		}
	})

	t.Run("deletes a repository robot that is only visible as a Quay grant", func(t *testing.T) {
		quay.ResetTestQuayClient()
		quayNoExistingRobot()
		var deleted []string
		quay.DeleteRobotAccountFunc = func(organization, robotName string) (bool, error) {
			deleted = append(deleted, robotName)
			return true, nil
		}
		quay.CreateRobotAccountFunc = func(organization, robotName string) (*quay.RobotAccount, error) {
			return &quay.RobotAccount{Name: robotName, Token: "t"}, nil
		}
		stale := federatedRobotShortName(repoPath, issuerB, false)
		quayFederatedGrants(stale)
		settings := &OIDCSettings{}
		settings.SetIdentities(identities[:1])
		r := oidcTestReconciler(settings)
		ir := newIR(nil)
		if err := r.reconcileOIDCFederation(context.Background(), ir); err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(deleted, stale) {
			t.Fatalf("deleted %v missing %s", deleted, stale)
		}
		if slices.Contains(deleted, federatedRobotShortName(repoPath, issuerA, false)) {
			t.Fatalf("current issuer robot was deleted: %v", deleted)
		}
	})
}

func TestEnsureFederatedRobotErrors(t *testing.T) {
	quayNoExisting := func() {
		quay.GetRobotAccountFunc = func(organization, robotName string) (*quay.RobotAccount, error) {
			return nil, nil
		}
	}
	subjects := []renderedOIDCSubject{{
		Issuer:    "https://oidc.example",
		Subject:   "system:serviceaccount:ns:sa",
		Audiences: []string{"quay"},
	}}

	t.Run("create error", func(t *testing.T) {
		quay.ResetTestQuayClient()
		quayNoExisting()
		quay.CreateRobotAccountFunc = func(organization, robotName string) (*quay.RobotAccount, error) {
			return nil, fmt.Errorf("create failed")
		}
		r := oidcTestReconciler(nil)
		err := r.ensureFederatedRobot(context.Background(), "robot", "ns/repo", true, subjects)
		if err == nil || err.Error() != "create failed" {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("nil robot", func(t *testing.T) {
		quay.ResetTestQuayClient()
		quayNoExisting()
		quay.CreateRobotAccountFunc = func(organization, robotName string) (*quay.RobotAccount, error) {
			return nil, nil
		}
		r := oidcTestReconciler(nil)
		err := r.ensureFederatedRobot(context.Background(), "robot", "ns/repo", true, subjects)
		if err == nil || !strings.Contains(err.Error(), "nil") {
			t.Fatalf("err = %v, want nil robot message", err)
		}
	})

	t.Run("permission error", func(t *testing.T) {
		quay.ResetTestQuayClient()
		quayNoExisting()
		quay.CreateRobotAccountFunc = func(organization, robotName string) (*quay.RobotAccount, error) {
			return &quay.RobotAccount{Name: robotName, Token: "t"}, nil
		}
		quay.AddPermissionsForRepositoryToAccountFunc = func(organization, imageRepository, accountName string, isRobot, isWrite bool) error {
			return fmt.Errorf("perm failed")
		}
		r := oidcTestReconciler(nil)
		err := r.ensureFederatedRobot(context.Background(), "robot", "ns/repo", true, subjects)
		if err == nil || err.Error() != "perm failed" {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("federation replace error", func(t *testing.T) {
		quay.ResetTestQuayClient()
		quayNoExisting()
		quay.CreateRobotAccountFunc = func(organization, robotName string) (*quay.RobotAccount, error) {
			return &quay.RobotAccount{Name: robotName, Token: "t"}, nil
		}
		quay.ReplaceRobotFederationFunc = func(organization, robotName string, entries []quay.RobotFederationConfig) error {
			return fmt.Errorf("fed failed")
		}
		r := oidcTestReconciler(nil)
		err := r.ensureFederatedRobot(context.Background(), "robot", "ns/repo", false, subjects)
		if err == nil || err.Error() != "fed failed" {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("conflicting audiences", func(t *testing.T) {
		quay.ResetTestQuayClient()
		quayNoExisting()
		quay.CreateRobotAccountFunc = func(organization, robotName string) (*quay.RobotAccount, error) {
			return &quay.RobotAccount{Name: robotName, Token: "t"}, nil
		}
		r := oidcTestReconciler(nil)
		err := r.ensureFederatedRobot(context.Background(), "robot", "ns/repo", true, []renderedOIDCSubject{
			{Issuer: "https://oidc.example", Subject: "sub", Audiences: []string{"a"}},
			{Issuer: "https://oidc.example", Subject: "sub", Audiences: []string{"b"}},
		})
		if err == nil || !strings.Contains(err.Error(), "conflicting audiences") {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestEnsureFederatedRobotWrites(t *testing.T) {
	subjects := []renderedOIDCSubject{{
		Issuer:    "https://oidc.example",
		Subject:   "system:serviceaccount:ns:sa",
		Audiences: []string{"quay"},
	}}
	const shortName = "robot"
	entries, err := federationEntries(subjects)
	if err != nil {
		t.Fatal(err)
	}
	writeRole := map[string]quay.UserAccount{
		quayRobotLoginName("org", shortName): {Role: "write"},
	}

	t.Run("skips writes when the robot federation and role already match", func(t *testing.T) {
		quay.ResetTestQuayClient()
		quay.GetRobotFederationFunc = func(organization, robotName string) ([]quay.RobotFederationConfig, error) {
			return entries, nil
		}
		quay.ListPermissionsForRepositoryFunc = func(organization, imageRepository string) (map[string]quay.UserAccount, error) {
			return writeRole, nil
		}
		var writes []string
		recordEnsureWrites(&writes)
		r := oidcTestReconciler(nil)
		if err := r.ensureFederatedRobot(context.Background(), shortName, "ns/repo", true, subjects); err != nil {
			t.Fatal(err)
		}
		if len(writes) != 0 {
			t.Fatalf("writes = %v", writes)
		}
	})

	t.Run("grants the role without rewriting federation when only the permission differs", func(t *testing.T) {
		quay.ResetTestQuayClient()
		quay.GetRobotFederationFunc = func(organization, robotName string) ([]quay.RobotFederationConfig, error) {
			return entries, nil
		}
		var writes []string
		recordEnsureWrites(&writes)
		r := oidcTestReconciler(nil)
		if err := r.ensureFederatedRobot(context.Background(), shortName, "ns/repo", true, subjects); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(writes, []string{"grant"}) {
			t.Fatalf("writes = %v", writes)
		}
	})

	t.Run("rewrites federation without granting when only the document differs", func(t *testing.T) {
		quay.ResetTestQuayClient()
		quay.ListPermissionsForRepositoryFunc = func(organization, imageRepository string) (map[string]quay.UserAccount, error) {
			return writeRole, nil
		}
		var writes []string
		recordEnsureWrites(&writes)
		r := oidcTestReconciler(nil)
		if err := r.ensureFederatedRobot(context.Background(), shortName, "ns/repo", true, subjects); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(writes, []string{"replace"}) {
			t.Fatalf("writes = %v", writes)
		}
	})

	t.Run("writes federation before the grant when both differ", func(t *testing.T) {
		quay.ResetTestQuayClient()
		var writes []string
		recordEnsureWrites(&writes)
		r := oidcTestReconciler(nil)
		if err := r.ensureFederatedRobot(context.Background(), shortName, "ns/repo", true, subjects); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(writes, []string{"replace", "grant"}) {
			t.Fatalf("writes = %v", writes)
		}
	})

	t.Run("creates a missing robot without reading its federation document", func(t *testing.T) {
		quay.ResetTestQuayClient()
		quayNoExistingRobot()
		quay.GetRobotFederationFunc = func(organization, robotName string) ([]quay.RobotFederationConfig, error) {
			t.Fatalf("federation read for missing robot %s", robotName)
			return nil, fmt.Errorf("Could not find robot with specified username")
		}
		var writes []string
		recordEnsureWrites(&writes)
		r := oidcTestReconciler(nil)
		if err := r.ensureFederatedRobot(context.Background(), shortName, "ns/repo", true, subjects); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(writes, []string{"create", "replace", "grant"}) {
			t.Fatalf("writes = %v", writes)
		}
	})
}

func TestDesiredOIDCFederation(t *testing.T) {
	const (
		ns          = "tenant"
		application = "app"
		issuerA     = "https://oidc.a.example"
		issuerB     = "https://oidc.b.example"
		imageName   = ns + "/shared"
	)
	identities := []OIDCIdentity{{
		Issuer:                         issuerA,
		SubjectTemplate:                "system:serviceaccount:{{.Namespace}}:{{.ServiceAccount}}",
		IntegrationTestSubjectTemplate: "system:serviceaccount:{{.Namespace}}:integration-test-{{.Application}}",
		Audiences:                      []string{"quay.example.com"},
	}}
	newLinked := func(name, component, image string) *irv1alpha1.ImageRepository {
		return &irv1alpha1.ImageRepository{
			ObjectMeta: metav1.ObjectMeta{
				Name:       name,
				Namespace:  ns,
				Finalizers: []string{ImageRepositoryFinalizer},
				Labels: map[string]string{
					ComponentNameLabelName:   component,
					ApplicationNameLabelName: application,
				},
			},
			Spec: irv1alpha1.ImageRepositorySpec{
				Image: irv1alpha1.ImageParameters{Name: image},
			},
		}
	}
	ir := newLinked("one", "comp-a", imageName)
	shared := newLinked("two", "comp-b", imageName)
	otherURL := newLinked("three", "comp-c", ns+"/other")
	pending := newLinked("pending", "comp-pending", imageName)
	pending.Finalizers = nil
	now := metav1.Now()
	deleting := newLinked("deleting", "comp-deleting", imageName)
	deleting.DeletionTimestamp = &now
	settings := &OIDCSettings{}
	settings.SetIdentities(identities)
	r := oidcTestReconcilerWithClient(settings, oidcFakeClient(t, ir, shared, otherURL, pending, deleting))

	plan, err := r.desiredOIDCFederation(context.Background(), ir, imageName, application, identities)
	if err != nil {
		t.Fatal(err)
	}
	if plan.imageName != imageName || plan.application != application {
		t.Fatalf("plan identity = %#v", plan)
	}
	if plan.message != "" {
		t.Fatalf("message = %q", plan.message)
	}
	if !slices.Equal(plan.issuers, []string{issuerA}) {
		t.Fatalf("issuers = %v", plan.issuers)
	}

	var subjects []string
	for _, subject := range plan.componentByIssuer[issuerA] {
		subjects = append(subjects, subject.Subject)
	}
	wantSubjects := []string{
		"system:serviceaccount:tenant:build-pipeline-comp-a",
		"system:serviceaccount:tenant:build-pipeline-comp-b",
	}
	for _, want := range wantSubjects {
		if !slices.Contains(subjects, want) {
			t.Fatalf("component subjects %v missing %s", subjects, want)
		}
	}
	if slices.Contains(subjects, "system:serviceaccount:tenant:build-pipeline-comp-c") {
		t.Fatalf("component subjects include a repository on another URL: %v", subjects)
	}
	if slices.Contains(subjects, "system:serviceaccount:tenant:build-pipeline-comp-pending") {
		t.Fatalf("component subjects include a repository without a finalizer: %v", subjects)
	}
	if slices.Contains(subjects, "system:serviceaccount:tenant:build-pipeline-comp-deleting") {
		t.Fatalf("component subjects include a deleting repository: %v", subjects)
	}
	if len(subjects) != len(wantSubjects) {
		t.Fatalf("component subjects = %v", subjects)
	}
	integration := plan.integrationByIssuer[issuerA]
	if len(integration) != 1 || integration[0].Subject != "system:serviceaccount:tenant:integration-test-app" {
		t.Fatalf("integration subjects = %#v", integration)
	}
	if _, ok := plan.componentByIssuer[issuerB]; ok {
		t.Fatalf("previous issuer without subjects was rendered: %#v", plan.componentByIssuer[issuerB])
	}
}

func TestCleanupFederatedRobots(t *testing.T) {
	const (
		ns          = "tenant"
		application = "app"
		issuer      = "https://oidc.example"
	)
	repoPath := ns + "/comp"

	scheme := runtime.NewScheme()
	if err := irv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := imagerepositoryv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	newIR := func(name string) *irv1alpha1.ImageRepository {
		return &irv1alpha1.ImageRepository{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: ns,
				Labels:    map[string]string{ApplicationNameLabelName: application},
			},
			Spec: irv1alpha1.ImageRepositorySpec{
				Image: irv1alpha1.ImageParameters{Name: repoPath},
			},
			Status: irv1alpha1.ImageRepositoryStatus{
				Credentials: irv1alpha1.CredentialsStatus{OIDCIssuers: []string{issuer, ""}},
				Image:       irv1alpha1.ImageStatus{URL: "quay.io/org/" + repoPath},
			},
		}
	}

	t.Run("no issuers is a no-op", func(t *testing.T) {
		quay.ResetTestQuayClient()
		var deleted []string
		quay.DeleteRobotAccountFunc = func(organization, robotName string) (bool, error) {
			deleted = append(deleted, robotName)
			return true, nil
		}
		ir := newIR("alone")
		ir.Status.Credentials.OIDCIssuers = nil
		r := oidcTestReconcilerWithClient(nil, fake.NewClientBuilder().WithScheme(scheme).Build())
		r.cleanupFederatedRobots(context.Background(), ir)
		if len(deleted) != 0 {
			t.Fatalf("deleted = %v", deleted)
		}
	})

	t.Run("deletes repository robots and unlinks the application robot when alone", func(t *testing.T) {
		quay.ResetTestQuayClient()
		var deleted, removed []string
		quay.DeleteRobotAccountFunc = func(organization, robotName string) (bool, error) {
			deleted = append(deleted, robotName)
			return true, nil
		}
		quay.RemovePermissionsForRepositoryFromAccountFunc = func(organization, imageRepository, accountName string, isRobot bool) error {
			removed = append(removed, accountName)
			return nil
		}
		ir := newIR("alone")
		wantDeleted := []string{
			federatedRobotShortName(repoPath, issuer, false),
			federatedRobotShortName(repoPath, issuer, true),
		}
		appRobot := federatedRobotShortName(applicationPullRobotScope(ns, application), issuer, true)
		quayFederatedGrants(append(wantDeleted, appRobot)...)
		r := oidcTestReconcilerWithClient(nil, fake.NewClientBuilder().WithScheme(scheme).WithObjects(ir).Build())
		r.cleanupFederatedRobots(context.Background(), ir)
		for _, name := range wantDeleted {
			if !slices.Contains(deleted, name) {
				t.Fatalf("deleted %v missing %s", deleted, name)
			}
		}
		if slices.Contains(deleted, appRobot) {
			t.Fatalf("application robot account was deleted: %v", deleted)
		}
		if !slices.Contains(removed, appRobot) {
			t.Fatalf("removed %v missing %s", removed, appRobot)
		}
	})

	t.Run("shared application keeps app robot and removes permission", func(t *testing.T) {
		quay.ResetTestQuayClient()
		var deleted []string
		var removedPerms []string
		quay.DeleteRobotAccountFunc = func(organization, robotName string) (bool, error) {
			deleted = append(deleted, robotName)
			return true, nil
		}
		quay.RemovePermissionsForRepositoryFromAccountFunc = func(organization, imageRepository, accountName string, isRobot bool) error {
			removedPerms = append(removedPerms, accountName)
			return nil
		}
		ir := newIR("one")
		other := newIR("two")
		other.Spec.Image.Name = ns + "/other"
		other.Status.Image.URL = "quay.io/org/" + ns + "/other"
		appRobot := federatedRobotShortName(applicationPullRobotScope(ns, application), issuer, true)
		pushRobot := federatedRobotShortName(repoPath, issuer, false)
		quayFederatedGrants(appRobot, pushRobot)
		settings := &OIDCSettings{}
		settings.SetIdentities([]OIDCIdentity{{Issuer: issuer}})
		r := oidcTestReconcilerWithClient(settings, fake.NewClientBuilder().WithScheme(scheme).WithObjects(ir, other).Build())
		r.cleanupFederatedRobots(context.Background(), ir)
		if slices.Contains(deleted, appRobot) {
			t.Fatalf("application robot should remain when another IR shares the application: deleted=%v", deleted)
		}
		if !slices.Contains(removedPerms, appRobot) {
			t.Fatalf("expected permission removal for %s, got %v", appRobot, removedPerms)
		}
		if !slices.Contains(deleted, pushRobot) {
			t.Fatal("per-repo push robot should still be deleted when Quay URL is not shared")
		}
	})

	t.Run("leaves robots when same-url check fails", func(t *testing.T) {
		quay.ResetTestQuayClient()
		var deleted []string
		quay.DeleteRobotAccountFunc = func(organization, robotName string) (bool, error) {
			deleted = append(deleted, robotName)
			return true, nil
		}
		ir := newIR("alone")
		cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ir).
			WithInterceptorFuncs(interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					return fmt.Errorf("same-url list boom")
				},
			}).Build()
		r := oidcTestReconcilerWithClient(nil, cl)
		r.cleanupFederatedRobots(context.Background(), ir)
		if len(deleted) != 0 {
			t.Fatalf("expected no deletes when same-url check fails, deleted=%v", deleted)
		}
	})

	t.Run("leaves robots when the permission list fails", func(t *testing.T) {
		quay.ResetTestQuayClient()
		var deleted []string
		quay.DeleteRobotAccountFunc = func(organization, robotName string) (bool, error) {
			deleted = append(deleted, robotName)
			return true, nil
		}
		quay.ListPermissionsForRepositoryFunc = func(organization, imageRepository string) (map[string]quay.UserAccount, error) {
			return nil, fmt.Errorf("permission list boom")
		}
		ir := newIR("alone")
		r := oidcTestReconcilerWithClient(nil, fake.NewClientBuilder().WithScheme(scheme).WithObjects(ir).Build())
		err := r.cleanupFederatedRobots(context.Background(), ir)
		if err == nil || !strings.Contains(err.Error(), "permission list boom") {
			t.Fatalf("err = %v", err)
		}
		if len(deleted) != 0 {
			t.Fatalf("expected no deletes when the permission list fails, deleted=%v", deleted)
		}
	})

	t.Run("unlinks the application robot when the label is gone", func(t *testing.T) {
		quay.ResetTestQuayClient()
		var deleted, removed []string
		quay.DeleteRobotAccountFunc = func(organization, robotName string) (bool, error) {
			deleted = append(deleted, robotName)
			return true, nil
		}
		quay.RemovePermissionsForRepositoryFromAccountFunc = func(organization, imageRepository, accountName string, isRobot bool) error {
			removed = append(removed, accountName)
			return nil
		}
		ir := newIR("nolabel")
		delete(ir.Labels, ApplicationNameLabelName)
		ir.Status.Credentials.OIDCIssuers = nil
		ir.Status.Credentials.OIDCApplication = ""
		appRobot := federatedRobotShortName(applicationPullRobotScope(ns, application), issuer, true)
		quayFederatedGrants(appRobot)
		r := oidcTestReconcilerWithClient(nil, fake.NewClientBuilder().WithScheme(scheme).WithObjects(ir).Build())
		if err := r.cleanupFederatedRobots(context.Background(), ir); err != nil {
			t.Fatal(err)
		}
		if slices.Contains(deleted, appRobot) {
			t.Fatalf("application robot account was deleted: %v", deleted)
		}
		if !slices.Contains(removed, appRobot) {
			t.Fatalf("removed %v missing application robot %s", removed, appRobot)
		}
	})
}

func TestDeleteQuayRobotError(t *testing.T) {
	quay.ResetTestQuayClient()
	quay.DeleteRobotAccountFunc = func(organization, robotName string) (bool, error) {
		return false, fmt.Errorf("delete boom")
	}
	r := oidcTestReconciler(nil)
	err := r.deleteQuayRobot(context.Background(), "robot")
	if err == nil || !strings.Contains(err.Error(), "delete boom") {
		t.Fatalf("err = %v", err)
	}
}

func TestCleanupFederatedRobotsSharedRepository(t *testing.T) {
	const (
		ns          = "tenant"
		application = "app"
		issuer      = "https://oidc.example"
		issuerBare  = "https://oidc.bare.example"
	)
	repoPath := ns + "/comp"
	pushRobot := federatedRobotShortName(repoPath, issuer, false)
	pullRobot := federatedRobotShortName(repoPath, issuer, true)
	barePush := federatedRobotShortName(repoPath, issuerBare, false)
	barePull := federatedRobotShortName(repoPath, issuerBare, true)
	appRobot := federatedRobotShortName(applicationPullRobotScope(ns, application), issuer, true)

	newRepo := func(name, component string) *irv1alpha1.ImageRepository {
		labels := map[string]string{ApplicationNameLabelName: application}
		if component != "" {
			labels[ComponentNameLabelName] = component
		}
		return &irv1alpha1.ImageRepository{
			ObjectMeta: metav1.ObjectMeta{
				Name:       name,
				Namespace:  ns,
				Labels:     labels,
				Finalizers: []string{ImageRepositoryFinalizer},
			},
			Spec: irv1alpha1.ImageRepositorySpec{Image: irv1alpha1.ImageParameters{Name: repoPath}},
			Status: irv1alpha1.ImageRepositoryStatus{
				Credentials: irv1alpha1.CredentialsStatus{OIDCIssuers: []string{issuer}},
				Image:       irv1alpha1.ImageStatus{URL: "quay.io/org/" + repoPath},
			},
		}
	}
	identities := []OIDCIdentity{{
		Issuer:                         issuer,
		SubjectTemplate:                "system:serviceaccount:{{.Namespace}}:{{.ServiceAccount}}",
		IntegrationTestSubjectTemplate: "system:serviceaccount:{{.Namespace}}:integration-test-{{.Application}}",
		Audiences:                      []string{"quay.example.com"},
	}}
	settings := &OIDCSettings{}
	settings.SetIdentities(identities)

	assertRepositoryRobotsDeleted := func(t *testing.T, deleted, removed []string) {
		t.Helper()
		for _, want := range []string{pushRobot, pullRobot} {
			if !slices.Contains(deleted, want) {
				t.Fatalf("deleted %v missing %s", deleted, want)
			}
		}
		if len(removed) != 0 {
			t.Fatalf("repository robots were unlinked instead of deleted: %v", removed)
		}
	}

	t.Run("deletes repository robots when the other object is not provisioned", func(t *testing.T) {
		quay.ResetTestQuayClient()
		var deleted, removed []string
		quay.DeleteRobotAccountFunc = func(organization, robotName string) (bool, error) {
			deleted = append(deleted, robotName)
			return true, nil
		}
		quay.RemovePermissionsForRepositoryFromAccountFunc = func(organization, imageRepository, accountName string, isRobot bool) error {
			removed = append(removed, accountName)
			return nil
		}
		ir := newRepo("one", "comp-a")
		other := newRepo("two", "comp-b")
		other.Finalizers = nil
		quayFederatedGrants(pushRobot, pullRobot)
		r := oidcTestReconcilerWithClient(settings, oidcFakeClient(t, ir, other))
		if err := r.cleanupFederatedRobots(context.Background(), ir); err != nil {
			t.Fatal(err)
		}
		assertRepositoryRobotsDeleted(t, deleted, removed)
	})

	t.Run("unlinks the application robot when the other object is not provisioned", func(t *testing.T) {
		quay.ResetTestQuayClient()
		var deleted, removed []string
		quay.DeleteRobotAccountFunc = func(organization, robotName string) (bool, error) {
			deleted = append(deleted, robotName)
			return true, nil
		}
		quay.RemovePermissionsForRepositoryFromAccountFunc = func(organization, imageRepository, accountName string, isRobot bool) error {
			removed = append(removed, accountName)
			return nil
		}
		ir := newRepo("one", "comp-a")
		other := newRepo("two", "comp-b")
		other.Finalizers = nil
		quayFederatedGrants(pushRobot, pullRobot, appRobot)
		r := oidcTestReconcilerWithClient(settings, oidcFakeClient(t, ir, other))
		if err := r.cleanupFederatedRobots(context.Background(), ir); err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{pushRobot, pullRobot} {
			if !slices.Contains(deleted, want) {
				t.Fatalf("deleted %v missing %s", deleted, want)
			}
		}
		if slices.Contains(deleted, appRobot) {
			t.Fatalf("application robot account was deleted: %v", deleted)
		}
		if !slices.Contains(removed, appRobot) {
			t.Fatalf("removed %v missing application robot %s", removed, appRobot)
		}
	})

	t.Run("deletes repository robots when the other object is deleting", func(t *testing.T) {
		quay.ResetTestQuayClient()
		var deleted, removed []string
		quay.DeleteRobotAccountFunc = func(organization, robotName string) (bool, error) {
			deleted = append(deleted, robotName)
			return true, nil
		}
		quay.RemovePermissionsForRepositoryFromAccountFunc = func(organization, imageRepository, accountName string, isRobot bool) error {
			removed = append(removed, accountName)
			return nil
		}
		ir := newRepo("one", "comp-a")
		other := newRepo("two", "comp-b")
		now := metav1.Now()
		other.DeletionTimestamp = &now
		quayFederatedGrants(pushRobot, pullRobot)
		r := oidcTestReconcilerWithClient(settings, oidcFakeClient(t, ir, other))
		if err := r.cleanupFederatedRobots(context.Background(), ir); err != nil {
			t.Fatal(err)
		}
		assertRepositoryRobotsDeleted(t, deleted, removed)
	})

	t.Run("rewrites federation from the remaining provisioned component", func(t *testing.T) {
		quay.ResetTestQuayClient()
		var deleted, removed, subjects []string
		quay.DeleteRobotAccountFunc = func(organization, robotName string) (bool, error) {
			deleted = append(deleted, robotName)
			return true, nil
		}
		quay.RemovePermissionsForRepositoryFromAccountFunc = func(organization, imageRepository, accountName string, isRobot bool) error {
			removed = append(removed, accountName)
			return nil
		}
		quay.ReplaceRobotFederationFunc = func(organization, robotName string, entries []quay.RobotFederationConfig) error {
			for _, entry := range entries {
				subjects = append(subjects, robotName+" "+entry.Subject)
			}
			return nil
		}
		ir := newRepo("one", "comp-a")
		other := newRepo("two", "comp-b")
		quayFederatedGrants(pushRobot, pullRobot, appRobot)
		r := oidcTestReconcilerWithClient(settings, oidcFakeClient(t, ir, other))
		if err := r.cleanupFederatedRobots(context.Background(), ir); err != nil {
			t.Fatal(err)
		}
		if len(deleted) != 0 || len(removed) != 0 {
			t.Fatalf("deleted=%v removed=%v", deleted, removed)
		}
		kept := "system:serviceaccount:tenant:build-pipeline-comp-b"
		dropped := "system:serviceaccount:tenant:build-pipeline-comp-a"
		for _, robot := range []string{pushRobot, pullRobot} {
			if !slices.Contains(subjects, robot+" "+kept) {
				t.Fatalf("subjects %v missing %s for %s", subjects, kept, robot)
			}
			if slices.Contains(subjects, robot+" "+dropped) {
				t.Fatalf("subjects %v still include deleted repository %s", subjects, dropped)
			}
		}
	})

	t.Run("deletes a repository robot whose issuer has no remaining component subject", func(t *testing.T) {
		quay.ResetTestQuayClient()
		var deleted, removed, replaced []string
		quay.DeleteRobotAccountFunc = func(organization, robotName string) (bool, error) {
			deleted = append(deleted, robotName)
			return true, nil
		}
		quay.RemovePermissionsForRepositoryFromAccountFunc = func(organization, imageRepository, accountName string, isRobot bool) error {
			removed = append(removed, accountName)
			return nil
		}
		quay.ReplaceRobotFederationFunc = func(organization, robotName string, entries []quay.RobotFederationConfig) error {
			replaced = append(replaced, robotName)
			return nil
		}
		both := &OIDCSettings{}
		both.SetIdentities([]OIDCIdentity{
			identities[0],
			{
				Issuer:                         issuerBare,
				IntegrationTestSubjectTemplate: "system:serviceaccount:{{.Namespace}}:integration-test-{{.Application}}",
				Audiences:                      []string{"quay.example.com"},
			},
		})
		ir := newRepo("one", "comp-a")
		other := newRepo("two", "comp-b")
		quayFederatedGrants(pushRobot, pullRobot, barePush, barePull, appRobot)
		r := oidcTestReconcilerWithClient(both, oidcFakeClient(t, ir, other))
		if err := r.cleanupFederatedRobots(context.Background(), ir); err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{barePush, barePull} {
			if !slices.Contains(deleted, want) {
				t.Fatalf("deleted %v missing %s", deleted, want)
			}
		}
		for _, kept := range []string{pushRobot, pullRobot, appRobot} {
			if slices.Contains(deleted, kept) || slices.Contains(removed, kept) {
				t.Fatalf("deleted=%v removed=%v changed %s", deleted, removed, kept)
			}
		}
		for _, robot := range []string{pushRobot, pullRobot} {
			if !slices.Contains(replaced, robot) {
				t.Fatalf("replaced %v missing %s", replaced, robot)
			}
		}
		if slices.Contains(replaced, barePush) || slices.Contains(replaced, barePull) {
			t.Fatalf("empty federation rewrite left the robot in place: %v", replaced)
		}
	})
}

func TestEnsureSecretCreatesDockerConfig(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := irv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	ir := &irv1alpha1.ImageRepository{
		ObjectMeta: metav1.ObjectMeta{Name: "ir", Namespace: "ns"},
	}
	robot := &quay.RobotAccount{Name: "org+robot", Token: "token"}
	const secretName = "ir-image-push"
	secretKey := types.NamespacedName{Namespace: ir.Namespace, Name: secretName}
	imageURL := "quay.io/org/ns/repo"

	settings := &OIDCSettings{}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ir).Build()
	r := oidcTestReconcilerWithClient(settings, cl)
	r.Scheme = scheme

	if err := r.EnsureSecret(context.Background(), ir, secretName, robot, imageURL, true); err != nil {
		t.Fatal(err)
	}
	got := &corev1.Secret{}
	if err := cl.Get(context.Background(), secretKey, got); err != nil {
		t.Fatal(err)
	}
	if got.Type != corev1.SecretTypeDockerConfigJson {
		t.Fatalf("secret type = %s", got.Type)
	}
	if len(got.OwnerReferences) == 0 || got.OwnerReferences[0].Name != ir.Name {
		t.Fatalf("owner references = %#v", got.OwnerReferences)
	}
}

func quayFederatedGrants(names ...string) {
	grants := map[string]quay.UserAccount{}
	for _, name := range names {
		grants[name] = quay.UserAccount{Name: name, IsRobot: true, Role: "read"}
	}
	quay.ListPermissionsForRepositoryFunc = func(organization, imageRepository string) (map[string]quay.UserAccount, error) {
		return grants, nil
	}
}

func quayNoExistingRobot() {
	quay.GetRobotAccountFunc = func(organization, robotName string) (*quay.RobotAccount, error) {
		return nil, nil
	}
}

func recordEnsureWrites(writes *[]string) {
	quay.CreateRobotAccountFunc = func(organization, robotName string) (*quay.RobotAccount, error) {
		*writes = append(*writes, "create")
		return &quay.RobotAccount{Name: robotName, Token: "t"}, nil
	}
	quay.ReplaceRobotFederationFunc = func(organization, robotName string, entries []quay.RobotFederationConfig) error {
		*writes = append(*writes, "replace")
		return nil
	}
	quay.AddPermissionsForRepositoryToAccountFunc = func(organization, imageRepository, accountName string, isRobot, isWrite bool) error {
		*writes = append(*writes, "grant")
		return nil
	}
}

func oidcFakeClient(t *testing.T, objects ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := irv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := imagerepositoryv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
}

func oidcTestReconciler(settings *OIDCSettings) *ImageRepositoryReconciler {
	return oidcTestReconcilerWithClient(settings, nil)
}

func oidcTestReconcilerWithClient(settings *OIDCSettings, cl client.Client) *ImageRepositoryReconciler {
	if settings == nil {
		settings = &OIDCSettings{}
	}
	return &ImageRepositoryReconciler{
		Client:           cl,
		QuayClient:       quay.TestQuayClient{},
		QuayOrganization: "org",
		QuayHost:         "quay.io",
		OIDC:             settings,
	}
}

func TestApplicationGrantWantedIsPerApplication(t *testing.T) {
	const (
		ns     = "tenant"
		issuer = "https://oidc.example"
	)
	identities := []OIDCIdentity{{
		Issuer:                         issuer,
		IntegrationTestSubjectTemplate: "system:serviceaccount:{{.Namespace}}:integration-test-{{.Application}}",
		Audiences:                      []string{"quay.example.com"},
	}}
	settings := &OIDCSettings{}
	settings.SetIdentities(identities)
	r := oidcTestReconciler(settings)
	scopes := federationScopes{
		namespace:        ns,
		pathApplications: []string{"app-a", "app-b"},
	}
	plan := oidcIssuerPlan{application: "app-a"}
	keys, err := r.integrationGrantKeys(scopes, plan)
	if err != nil {
		t.Fatal(err)
	}
	robotA := parsedFederatedRobot{
		scopeHash:  oidcScopeHash(applicationPullRobotScope(ns, "app-a")),
		issuerHash: oidcIssuerHash(issuer),
	}
	if applicationGrantWanted(robotA, keys) {
		t.Fatal("app-a kept a grant rendered only for app-b")
	}
	robotB := parsedFederatedRobot{
		scopeHash:  oidcScopeHash(applicationPullRobotScope(ns, "app-b")),
		issuerHash: oidcIssuerHash(issuer),
	}
	if !applicationGrantWanted(robotB, keys) {
		t.Fatal("app-b grant was dropped")
	}
}

func TestFederationConfigsMatchRejectsAPIScopes(t *testing.T) {
	desired := []quay.RobotFederationConfig{{
		Issuer:    "https://oidc.example",
		Subject:   "sub",
		Audiences: []string{"quay"},
	}}
	stored := []quay.RobotFederationConfig{{
		Issuer:    "https://oidc.example",
		Subject:   "sub",
		Audiences: []string{"quay"},
		APIScopes: []string{"org:admin"},
	}}
	if federationConfigsMatch(stored, desired) {
		t.Fatal("stored api_scopes were treated as compliant")
	}
	if !federationConfigsMatch(desired, desired) {
		t.Fatal("registry-only config should match")
	}
}

func TestCleanupFederatedRobotsUsesRecordedPath(t *testing.T) {
	const ns = "tenant"
	original := ns + "/original"
	quay.ResetTestQuayClient()
	var listed []string
	quay.ListPermissionsForRepositoryFunc = func(organization, imageRepository string) (map[string]quay.UserAccount, error) {
		listed = append(listed, imageRepository)
		return map[string]quay.UserAccount{}, nil
	}
	ir := &irv1alpha1.ImageRepository{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "ir",
			Namespace: ns,
			Annotations: map[string]string{
				provisionedRepositoryAnnotation: original,
			},
		},
		Spec: irv1alpha1.ImageRepositorySpec{
			Image: irv1alpha1.ImageParameters{Name: ns + "/edited"},
		},
	}
	r := oidcTestReconciler(nil)
	if err := r.cleanupFederatedRobots(context.Background(), ir); err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 || listed[0] != original {
		t.Fatalf("listed %v, want %s", listed, original)
	}
}
