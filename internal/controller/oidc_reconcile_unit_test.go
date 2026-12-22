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
	apierrors "k8s.io/apimachinery/pkg/api/errors"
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
		r := oidcTestReconciler(&OIDCSettings{})
		ir := newIR([]string{issuerA, issuerB})
		if err := r.reconcileOIDCFederation(context.Background(), ir); err != nil {
			t.Fatal(err)
		}
		wantDeleted := []string{
			federatedRobotShortName(repoPath, issuerA, false),
			federatedRobotShortName(repoPath, issuerA, true),
			federatedRobotShortName(applicationPullRobotScope(ns, application), issuerA, true),
			federatedRobotShortName(repoPath, issuerB, false),
			federatedRobotShortName(repoPath, issuerB, true),
			federatedRobotShortName(applicationPullRobotScope(ns, application), issuerB, true),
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
		r := oidcTestReconciler(settings)
		ir := newIR([]string{issuerA, issuerB})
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
		r := oidcTestReconciler(settings)
		ir := newIR([]string{issuerA})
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

	t.Run("relabel deletes the previous application robot when it is the last repository", func(t *testing.T) {
		quay.ResetTestQuayClient()
		quayNoExistingRobot()
		var created, deleted []string
		quay.CreateRobotAccountFunc = func(organization, robotName string) (*quay.RobotAccount, error) {
			created = append(created, robotName)
			return &quay.RobotAccount{Name: robotName, Token: "t"}, nil
		}
		quay.DeleteRobotAccountFunc = func(organization, robotName string) (bool, error) {
			deleted = append(deleted, robotName)
			return true, nil
		}
		settings := &OIDCSettings{}
		settings.SetIdentities(identities[:1])
		ir := newIR([]string{issuerA})
		ir.Status.Credentials.OIDCApplication = "old-app"
		r := oidcTestReconcilerWithClient(settings, oidcFakeClient(t, ir))
		if err := r.reconcileOIDCFederation(context.Background(), ir); err != nil {
			t.Fatal(err)
		}
		oldRobot := federatedRobotShortName(applicationPullRobotScope(ns, "old-app"), issuerA, true)
		newRobot := federatedRobotShortName(applicationPullRobotScope(ns, application), issuerA, true)
		if !slices.Contains(deleted, oldRobot) {
			t.Fatalf("deleted %v missing previous application robot %s", deleted, oldRobot)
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
		ir := newIR([]string{issuerA})
		ir.Status.Credentials.OIDCApplication = "old-app"
		other := newIR(nil)
		other.Name = "ir-other"
		other.Labels[ApplicationNameLabelName] = "old-app"
		other.Spec.Image.Name = ns + "/other"
		other.Status.Image.URL = "quay.io/org/" + ns + "/other"
		r := oidcTestReconcilerWithClient(settings, oidcFakeClient(t, ir, other))
		if err := r.reconcileOIDCFederation(context.Background(), ir); err != nil {
			t.Fatal(err)
		}
		oldRobot := federatedRobotShortName(applicationPullRobotScope(ns, "old-app"), issuerA, true)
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
				Name:      name,
				Namespace: ns,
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
	settings := &OIDCSettings{}
	settings.SetIdentities(identities)
	r := oidcTestReconcilerWithClient(settings, oidcFakeClient(t, ir, shared, otherURL))

	previous := []string{issuerB, ""}
	plan, err := r.desiredOIDCFederation(context.Background(), ir, imageName, application, previous, "old-app", identities)
	if err != nil {
		t.Fatal(err)
	}
	if plan.imageName != imageName || plan.application != application || plan.previousApp != "old-app" {
		t.Fatalf("plan identity = %#v", plan)
	}
	if !slices.Equal(plan.previous, previous) {
		t.Fatalf("previous = %v", plan.previous)
	}
	if plan.message != "" {
		t.Fatalf("message = %q", plan.message)
	}
	if !slices.Equal(plan.issuers, []string{issuerA, issuerB}) {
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

	t.Run("deletes repo and application robots when alone", func(t *testing.T) {
		quay.ResetTestQuayClient()
		var deleted []string
		quay.DeleteRobotAccountFunc = func(organization, robotName string) (bool, error) {
			deleted = append(deleted, robotName)
			return true, nil
		}
		ir := newIR("alone")
		r := oidcTestReconcilerWithClient(nil, fake.NewClientBuilder().WithScheme(scheme).WithObjects(ir).Build())
		r.cleanupFederatedRobots(context.Background(), ir)
		want := []string{
			federatedRobotShortName(repoPath, issuer, false),
			federatedRobotShortName(repoPath, issuer, true),
			federatedRobotShortName(applicationPullRobotScope(ns, application), issuer, true),
		}
		for _, name := range want {
			if !slices.Contains(deleted, name) {
				t.Fatalf("deleted %v missing %s", deleted, name)
			}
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
		r := oidcTestReconcilerWithClient(nil, fake.NewClientBuilder().WithScheme(scheme).WithObjects(ir, other).Build())
		r.cleanupFederatedRobots(context.Background(), ir)

		appRobot := federatedRobotShortName(applicationPullRobotScope(ns, application), issuer, true)
		if slices.Contains(deleted, appRobot) {
			t.Fatalf("application robot should remain when another IR shares the application: deleted=%v", deleted)
		}
		if !slices.Contains(removedPerms, appRobot) {
			t.Fatalf("expected permission removal for %s, got %v", appRobot, removedPerms)
		}
		if !slices.Contains(deleted, federatedRobotShortName(repoPath, issuer, false)) {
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

	t.Run("leaves robots when application check fails", func(t *testing.T) {
		quay.ResetTestQuayClient()
		var deleted []string
		quay.DeleteRobotAccountFunc = func(organization, robotName string) (bool, error) {
			deleted = append(deleted, robotName)
			return true, nil
		}
		ir := newIR("alone")
		konfluxLists := 0
		applicationLookupFailed := false
		cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ir).
			WithInterceptorFuncs(interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if _, ok := list.(*irv1alpha1.ImageRepositoryList); ok {
						konfluxLists++
						// ImageRepositoryForSameUrlExists lists the new group once.
						// The next new-group list is otherImageRepositoryForApplication.
						if konfluxLists > 1 {
							applicationLookupFailed = true
							return fmt.Errorf("application list boom")
						}
					}
					return c.List(ctx, list, opts...)
				},
			}).Build()
		r := oidcTestReconcilerWithClient(nil, cl)
		err := r.cleanupFederatedRobots(context.Background(), ir)
		if err == nil || !strings.Contains(err.Error(), "application list boom") {
			t.Fatalf("err = %v", err)
		}
		if !applicationLookupFailed {
			t.Fatal("application lookup was not the call that failed")
		}
		if len(deleted) != 0 {
			t.Fatalf("expected no deletes when application check fails, deleted=%v", deleted)
		}
	})

	t.Run("uses the recorded application when the label is gone", func(t *testing.T) {
		quay.ResetTestQuayClient()
		var deleted []string
		quay.DeleteRobotAccountFunc = func(organization, robotName string) (bool, error) {
			deleted = append(deleted, robotName)
			return true, nil
		}
		ir := newIR("nolabel")
		delete(ir.Labels, ApplicationNameLabelName)
		ir.Status.Credentials.OIDCApplication = application
		r := oidcTestReconcilerWithClient(nil, fake.NewClientBuilder().WithScheme(scheme).WithObjects(ir).Build())
		if err := r.cleanupFederatedRobots(context.Background(), ir); err != nil {
			t.Fatal(err)
		}
		appRobot := federatedRobotShortName(applicationPullRobotScope(ns, application), issuer, true)
		if !slices.Contains(deleted, appRobot) {
			t.Fatalf("deleted %v missing recorded application robot %s", deleted, appRobot)
		}
	})
}

func TestOtherImageRepositoryForApplication(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := irv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := imagerepositoryv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	ir := &irv1alpha1.ImageRepository{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "one",
			Namespace: "ns",
			Labels:    map[string]string{ApplicationNameLabelName: "app"},
		},
	}
	other := &irv1alpha1.ImageRepository{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "two",
			Namespace: "ns",
			Labels:    map[string]string{ApplicationNameLabelName: "app"},
		},
	}
	unrelated := &irv1alpha1.ImageRepository{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "three",
			Namespace: "ns",
			Labels:    map[string]string{ApplicationNameLabelName: "other"},
		},
	}

	t.Run("finds another repository in the same application", func(t *testing.T) {
		r := oidcTestReconcilerWithClient(nil, fake.NewClientBuilder().WithScheme(scheme).WithObjects(ir, other, unrelated).Build())
		found, err := r.otherImageRepositoryForApplication(context.Background(), ir, "app")
		if err != nil || !found {
			t.Fatalf("found=%v err=%v", found, err)
		}
	})

	t.Run("false when alone", func(t *testing.T) {
		r := oidcTestReconcilerWithClient(nil, fake.NewClientBuilder().WithScheme(scheme).WithObjects(ir, unrelated).Build())
		found, err := r.otherImageRepositoryForApplication(context.Background(), ir, "app")
		if err != nil || found {
			t.Fatalf("found=%v err=%v", found, err)
		}
	})

	t.Run("finds old-group repository in the same application", func(t *testing.T) {
		old := &imagerepositoryv1alpha1.ImageRepository{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "old-two",
				Namespace: "ns",
				Labels:    map[string]string{ApplicationNameLabelName: "app"},
			},
		}
		r := oidcTestReconcilerWithClient(nil, fake.NewClientBuilder().WithScheme(scheme).WithObjects(ir, old).Build())
		found, err := r.otherImageRepositoryForApplication(context.Background(), ir, "app")
		if err != nil || !found {
			t.Fatalf("found=%v err=%v", found, err)
		}
	})
}

func TestDeleteIssuersRobotsSkipsEmptyAndDuplicates(t *testing.T) {
	quay.ResetTestQuayClient()
	var deleted []string
	quay.DeleteRobotAccountFunc = func(organization, robotName string) (bool, error) {
		deleted = append(deleted, robotName)
		return true, nil
	}
	r := oidcTestReconciler(nil)
	ir := &irv1alpha1.ImageRepository{
		ObjectMeta: metav1.ObjectMeta{Name: "ir", Namespace: "ns", Labels: map[string]string{ApplicationNameLabelName: "app"}},
	}
	if err := r.deleteIssuersRobots(context.Background(), ir, "ns/repo", "app", []string{"", "https://a", "https://a"}); err != nil {
		t.Fatal(err)
	}
	if len(deleted) != 3 {
		t.Fatalf("deleted count = %d (%v), want 3 unique robots for one issuer", len(deleted), deleted)
	}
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

	ir := &irv1alpha1.ImageRepository{
		ObjectMeta: metav1.ObjectMeta{Name: "ir", Namespace: "ns", Labels: map[string]string{ApplicationNameLabelName: "app"}},
	}
	err = r.deleteIssuersRobots(context.Background(), ir, "ns/repo", "app", []string{"https://a"})
	if err == nil || !strings.Contains(err.Error(), "delete boom") {
		t.Fatalf("deleteIssuersRobots err = %v", err)
	}
}

func TestCleanupFederatedRobotsSharedRepository(t *testing.T) {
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

	ir := &irv1alpha1.ImageRepository{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "one",
			Namespace: ns,
			Labels:    map[string]string{ApplicationNameLabelName: application},
		},
		Spec: irv1alpha1.ImageRepositorySpec{Image: irv1alpha1.ImageParameters{Name: repoPath}},
		Status: irv1alpha1.ImageRepositoryStatus{
			Credentials: irv1alpha1.CredentialsStatus{OIDCIssuers: []string{issuer}},
			Image:       irv1alpha1.ImageStatus{URL: "quay.io/org/" + repoPath},
		},
	}
	other := ir.DeepCopy()
	other.Name = "two"

	quay.ResetTestQuayClient()
	var deleted, removedPerms, replaced []string
	quay.DeleteRobotAccountFunc = func(organization, robotName string) (bool, error) {
		deleted = append(deleted, robotName)
		return true, nil
	}
	quay.RemovePermissionsForRepositoryFromAccountFunc = func(organization, imageRepository, accountName string, isRobot bool) error {
		removedPerms = append(removedPerms, accountName)
		return nil
	}
	quay.ReplaceRobotFederationFunc = func(organization, robotName string, entries []quay.RobotFederationConfig) error {
		replaced = append(replaced, robotName)
		return nil
	}
	r := oidcTestReconcilerWithClient(nil, fake.NewClientBuilder().WithScheme(scheme).WithObjects(ir, other).Build())
	if err := r.cleanupFederatedRobots(context.Background(), ir); err != nil {
		t.Fatal(err)
	}
	if len(deleted) != 0 {
		t.Fatalf("shared Quay URL must keep robots, deleted=%v", deleted)
	}
	if len(removedPerms) != 0 {
		t.Fatalf("shared Quay URL must keep the application grant, removed=%v", removedPerms)
	}
	for _, want := range []string{
		federatedRobotShortName(repoPath, issuer, false),
		federatedRobotShortName(repoPath, issuer, true),
	} {
		if !slices.Contains(replaced, want) {
			t.Fatalf("replaced %v missing refreshed robot %s", replaced, want)
		}
	}
}

func TestEnsureSecretLongLivedDisabled(t *testing.T) {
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

	t.Run("skips create when disable flag is set", func(t *testing.T) {
		settings := &OIDCSettings{}
		settings.SetDisableLongLivedRobotSecrets(true)
		cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ir).Build()
		r := oidcTestReconcilerWithClient(settings, cl)
		r.Scheme = scheme

		if err := r.EnsureSecret(context.Background(), ir, secretName, robot, imageURL, true); err != nil {
			t.Fatal(err)
		}
		err := cl.Get(context.Background(), secretKey, &corev1.Secret{})
		if !apierrors.IsNotFound(err) {
			t.Fatalf("secret should not be created, get err=%v", err)
		}
	})

	t.Run("leaves an existing secret in place", func(t *testing.T) {
		existing := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: secretName, Namespace: ir.Namespace},
			Type:       corev1.SecretTypeDockerConfigJson,
			Data: map[string][]byte{
				corev1.DockerConfigJsonKey: []byte(`{"auths":{"old":{"auth":"old"}}}`),
			},
		}
		settings := &OIDCSettings{}
		settings.SetDisableLongLivedRobotSecrets(true)
		cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ir, existing).Build()
		r := oidcTestReconcilerWithClient(settings, cl)
		r.Scheme = scheme

		if err := r.EnsureSecret(context.Background(), ir, secretName, robot, imageURL, true); err != nil {
			t.Fatal(err)
		}
		got := &corev1.Secret{}
		if err := cl.Get(context.Background(), secretKey, got); err != nil {
			t.Fatal(err)
		}
		if string(got.Data[corev1.DockerConfigJsonKey]) != string(existing.Data[corev1.DockerConfigJsonKey]) {
			t.Fatalf("existing secret was modified: %q", got.Data[corev1.DockerConfigJsonKey])
		}
	})

	t.Run("creates secret when disable flag is off", func(t *testing.T) {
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
	})

	t.Run("still writes the namespace pull secret when the flag is set", func(t *testing.T) {
		settings := &OIDCSettings{}
		settings.SetDisableLongLivedRobotSecrets(true)
		cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ir).Build()
		r := oidcTestReconcilerWithClient(settings, cl)
		r.Scheme = scheme
		if err := r.EnsureSecret(context.Background(), ir, namespacePullSecretName, robot, imageURL, false); err != nil {
			t.Fatal(err)
		}
		got := &corev1.Secret{}
		if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ir.Namespace, Name: namespacePullSecretName}, got); err != nil {
			t.Fatal(err)
		}
	})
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
