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
	"github.com/konflux-ci/image-controller/pkg/quay"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TestSecurityReviewFindings reproduces each controller finding from the OIDC
// federation review. Each subtest fails if that finding is reintroduced.
func TestSecurityReviewFindings(t *testing.T) {
	const (
		ns      = "tenant"
		issuerA = "https://oidc.a.example"
		issuerB = "https://oidc.b.example"
		token   = "quay-robot-token-secret"
	)
	repoPath := ns + "/comp"

	t.Run("unknown scope and foreign principal do not delete the robot", func(t *testing.T) {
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
		// These short names are robots in this organization. The old parser
		// accepted the foreign login and the user account as those robots.
		ourPush := federatedRobotShortName(repoPath, issuerB, false)
		ourPull := federatedRobotShortName(repoPath, issuerB, true)
		foreign := "otherorg+" + ourPush
		unknown := "k0123456789_0123456789abcdef0123"
		quay.ListPermissionsForRepositoryFunc = func(organization, imageRepository string) (map[string]quay.UserAccount, error) {
			return map[string]quay.UserAccount{
				unknown: {Name: unknown, IsRobot: true, Role: "read"},
				foreign: {Name: foreign, IsRobot: true, Role: "write"},
				ourPull: {Name: ourPull, IsRobot: false, Role: "write"},
			}, nil
		}
		settings := &OIDCSettings{}
		settings.SetIdentities([]OIDCIdentity{{
			Issuer:          issuerA,
			SubjectTemplate: "system:serviceaccount:{{.Namespace}}:{{.ServiceAccount}}",
			Audiences:       []string{"quay.example.com"},
		}})
		ir := &irv1alpha1.ImageRepository{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "ir",
				Namespace: ns,
				Labels:    map[string]string{ComponentNameLabelName: "comp"},
			},
			Spec: irv1alpha1.ImageRepositorySpec{
				Image: irv1alpha1.ImageParameters{Name: repoPath},
			},
			Status: irv1alpha1.ImageRepositoryStatus{
				Image: irv1alpha1.ImageStatus{URL: "quay.io/org/" + repoPath},
			},
		}
		if err := oidcTestReconciler(settings).reconcileOIDCFederation(context.Background(), ir); err != nil {
			t.Fatal(err)
		}
		if slices.Contains(deleted, unknown) || slices.Contains(deleted, ourPush) || slices.Contains(deleted, ourPull) {
			t.Fatalf("deleted %v", deleted)
		}
		if !slices.Contains(removed, unknown) {
			t.Fatalf("removed %v missing unknown-scope grant", removed)
		}
		if slices.Contains(removed, foreign) || slices.Contains(removed, ourPull) || slices.Contains(removed, ourPush) {
			t.Fatalf("foreign or user principal was treated as our robot: %v", removed)
		}
	})

	t.Run("reconcile error does not include organization robot tokens", func(t *testing.T) {
		quay.ResetTestQuayClient()
		quayNoExistingRobot()
		quay.CreateRobotAccountFunc = func(organization, robotName string) (*quay.RobotAccount, error) {
			return &quay.RobotAccount{Name: robotName, Token: "t"}, nil
		}
		quay.GetAllRobotAccountsFunc = func(organization string) ([]quay.RobotAccount, error) {
			return nil, fmt.Errorf("failed to unmarshal robot account list: token %s", token)
		}
		settings := &OIDCSettings{}
		settings.SetIdentities([]OIDCIdentity{{
			Issuer:          issuerA,
			SubjectTemplate: "system:serviceaccount:{{.Namespace}}:{{.ServiceAccount}}",
			Audiences:       []string{"quay.example.com"},
		}})
		ir := &irv1alpha1.ImageRepository{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "ir",
				Namespace: ns,
				Labels:    map[string]string{ComponentNameLabelName: "comp"},
			},
			Spec: irv1alpha1.ImageRepositorySpec{
				Image: irv1alpha1.ImageParameters{Name: repoPath},
			},
		}
		err := oidcTestReconciler(settings).reconcileOIDCFederation(context.Background(), ir)
		if err != nil && strings.Contains(err.Error(), token) {
			t.Fatalf("reconcile error includes robot token: %v", err)
		}
		if err != nil {
			t.Fatal(err)
		}
	})

	t.Run("application grant is removed when only another application renders the issuer", func(t *testing.T) {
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
		settings := &OIDCSettings{}
		settings.SetIdentities([]OIDCIdentity{{
			Issuer:                         issuerA,
			IntegrationTestSubjectTemplate: "system:serviceaccount:{{.Namespace}}:integration-test-{{.Application}}",
			Audiences:                      []string{"quay.example.com"},
		}})
		r := oidcTestReconciler(settings)
		appARobot := federatedRobotShortName(applicationPullRobotScope(ns, "app-a"), issuerA, true)
		appBRobot := federatedRobotShortName(applicationPullRobotScope(ns, "app-b"), issuerA, true)
		quay.ListPermissionsForRepositoryFunc = func(organization, imageRepository string) (map[string]quay.UserAccount, error) {
			return map[string]quay.UserAccount{
				appARobot: {Name: appARobot, IsRobot: true, Role: "read"},
				appBRobot: {Name: appBRobot, IsRobot: true, Role: "read"},
			}, nil
		}
		scopes := federationScopes{
			imageName:        repoPath,
			namespace:        ns,
			imageScope:       oidcScopeHash(repoPath),
			pathApplications: []string{"app-a", "app-b"},
			namespaceApplicationScopes: map[string]struct{}{
				oidcScopeHash(applicationPullRobotScope(ns, "app-a")): {},
				oidcScopeHash(applicationPullRobotScope(ns, "app-b")): {},
			},
			namespaceImageScopes: map[string]struct{}{},
		}
		// app-a stopped rendering the issuer. app-b, on the same path, still does.
		plan := oidcIssuerPlan{application: "app-a", imageName: repoPath}
		ir := &irv1alpha1.ImageRepository{ObjectMeta: metav1.ObjectMeta{Name: "ir", Namespace: ns}}
		if err := r.revokeUnmatchedFederatedRobots(context.Background(), ir, scopes, plan, false); err != nil {
			t.Fatal(err)
		}
		if slices.Contains(deleted, appARobot) || slices.Contains(deleted, appBRobot) {
			t.Fatalf("application robot account was deleted: %v", deleted)
		}
		if !slices.Contains(removed, appARobot) {
			t.Fatalf("removed %v missing app-a grant", removed)
		}
		if slices.Contains(removed, appBRobot) {
			t.Fatalf("app-b grant was removed: %v", removed)
		}
	})

	t.Run("obsolete grant is revoked when replacement federation fails", func(t *testing.T) {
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
		settings.SetIdentities([]OIDCIdentity{{
			Issuer:          issuerA,
			SubjectTemplate: "system:serviceaccount:{{.Namespace}}:{{.ServiceAccount}}",
			Audiences:       []string{"quay.example.com"},
		}})
		ir := &irv1alpha1.ImageRepository{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "ir",
				Namespace: ns,
				Labels:    map[string]string{ComponentNameLabelName: "comp"},
			},
			Spec: irv1alpha1.ImageRepositorySpec{
				Image: irv1alpha1.ImageParameters{Name: repoPath},
			},
			Status: irv1alpha1.ImageRepositoryStatus{
				Image: irv1alpha1.ImageStatus{URL: "quay.io/org/" + repoPath},
			},
		}
		err := oidcTestReconciler(settings).reconcileOIDCFederation(context.Background(), ir)
		if err == nil || !strings.Contains(err.Error(), "ensure boom") {
			t.Fatalf("err = %v", err)
		}
		if !slices.Contains(deleted, stale) {
			t.Fatalf("deleted %v missing %s", deleted, stale)
		}
	})

	t.Run("unprovisioned sibling is not added to the shared push robot", func(t *testing.T) {
		quay.ResetTestQuayClient()
		quayNoExistingRobot()
		quay.CreateRobotAccountFunc = func(organization, robotName string) (*quay.RobotAccount, error) {
			return &quay.RobotAccount{Name: robotName, Token: "t"}, nil
		}
		replaced := map[string][]quay.RobotFederationConfig{}
		quay.ReplaceRobotFederationFunc = func(organization, robotName string, entries []quay.RobotFederationConfig) error {
			replaced[robotName] = append([]quay.RobotFederationConfig(nil), entries...)
			return nil
		}
		imageName := ns + "/shared"
		imageURL := "quay.io/org/" + imageName
		newRepo := func(name, component string) *irv1alpha1.ImageRepository {
			return &irv1alpha1.ImageRepository{
				ObjectMeta: metav1.ObjectMeta{
					Name:      name,
					Namespace: ns,
					Labels: map[string]string{
						ComponentNameLabelName:   component,
						ApplicationNameLabelName: "app",
					},
				},
				Spec: irv1alpha1.ImageRepositorySpec{
					Image: irv1alpha1.ImageParameters{Name: imageName},
				},
				Status: irv1alpha1.ImageRepositoryStatus{
					Image: irv1alpha1.ImageStatus{URL: imageURL},
				},
			}
		}
		current := newRepo("current", "comp-a")
		current.Finalizers = []string{ImageRepositoryFinalizer}
		pending := newRepo("pending", "comp-pending")
		settings := &OIDCSettings{}
		settings.SetIdentities([]OIDCIdentity{{
			Issuer:          issuerA,
			SubjectTemplate: "system:serviceaccount:{{.Namespace}}:{{.ServiceAccount}}",
			Audiences:       []string{"quay.example.com"},
		}})
		r := oidcTestReconcilerWithClient(settings, oidcFakeClient(t, current, pending))
		if err := r.reconcileOIDCFederation(context.Background(), current); err != nil {
			t.Fatal(err)
		}
		push := federatedRobotShortName(imageName, issuerA, false)
		var subjects []string
		for _, entry := range replaced[push] {
			subjects = append(subjects, entry.Subject)
		}
		if !slices.Contains(subjects, "system:serviceaccount:tenant:build-pipeline-comp-a") {
			t.Fatalf("push federation = %v", subjects)
		}
		if slices.Contains(subjects, "system:serviceaccount:tenant:build-pipeline-comp-pending") {
			t.Fatalf("unprovisioned sibling was granted access: %v", subjects)
		}
	})

	t.Run("stored api_scopes are rewritten", func(t *testing.T) {
		quay.ResetTestQuayClient()
		const shortName = "kfederationrobot"
		replaced := false
		quay.GetRobotAccountFunc = func(organization, robotName string) (*quay.RobotAccount, error) {
			return &quay.RobotAccount{Name: robotName}, nil
		}
		quay.GetRobotFederationFunc = func(organization, robotName string) ([]quay.RobotFederationConfig, error) {
			return []quay.RobotFederationConfig{{
				Issuer:    issuerA,
				Subject:   "system:serviceaccount:tenant:build-pipeline-comp",
				Audiences: []string{"quay.example.com"},
				APIScopes: []string{"org:admin"},
			}}, nil
		}
		quay.ListPermissionsForRepositoryFunc = func(organization, imageRepository string) (map[string]quay.UserAccount, error) {
			return map[string]quay.UserAccount{
				shortName: {Name: shortName, IsRobot: true, Role: "write"},
			}, nil
		}
		quay.ReplaceRobotFederationFunc = func(organization, robotName string, entries []quay.RobotFederationConfig) error {
			replaced = true
			for _, entry := range entries {
				if len(entry.APIScopes) > 0 {
					t.Fatalf("rewrite sent api_scopes: %#v", entry)
				}
			}
			return nil
		}
		r := oidcTestReconciler(nil)
		err := r.ensureFederatedRobot(context.Background(), shortName, repoPath, true, []renderedOIDCSubject{{
			Issuer:    issuerA,
			Subject:   "system:serviceaccount:tenant:build-pipeline-comp",
			Audiences: []string{"quay.example.com"},
		}})
		if err != nil {
			t.Fatal(err)
		}
		if !replaced {
			t.Fatal("binding with api_scopes was accepted")
		}
	})

	t.Run("wiped status still revokes grants on the provisioned repository", func(t *testing.T) {
		quay.ResetTestQuayClient()
		const issuer = "https://oidc.example"
		original := ns + "/original"
		edited := ns + "/edited"
		var listed, deleted []string
		robot := federatedRobotShortName(original, issuer, false)
		quay.ListPermissionsForRepositoryFunc = func(organization, imageRepository string) (map[string]quay.UserAccount, error) {
			listed = append(listed, imageRepository)
			if imageRepository != original {
				return map[string]quay.UserAccount{}, nil
			}
			return map[string]quay.UserAccount{
				robot: {Name: robot, IsRobot: true, Role: "write"},
			}, nil
		}
		quay.DeleteRobotAccountFunc = func(organization, robotName string) (bool, error) {
			deleted = append(deleted, robotName)
			return true, nil
		}
		ir := &irv1alpha1.ImageRepository{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "legacy",
				Namespace: ns,
				Annotations: map[string]string{
					provisionedRepositoryAnnotationOldModel: original,
				},
			},
			Spec: irv1alpha1.ImageRepositorySpec{
				Image: irv1alpha1.ImageParameters{Name: edited},
			},
		}
		r := oidcTestReconciler(nil)
		r.IsOldGroup = true
		if err := r.cleanupFederatedRobots(context.Background(), ir); err != nil {
			t.Fatal(err)
		}
		if len(listed) != 1 || listed[0] != original {
			t.Fatalf("listed %v, want %s", listed, original)
		}
		if !slices.Contains(deleted, robot) {
			t.Fatalf("deleted %v missing grant on %s", deleted, original)
		}
	})
}
