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
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestFederatedRobotShortNameMatchesPlan(t *testing.T) {
	// Repository path is the image URL path after the organization segment.
	// quay.io/quay-organization/image-controller-tenant/image-controller
	// -> repository path image-controller-tenant/image-controller.
	const repoPath = "image-controller-tenant/image-controller"
	const issuerA = "https://oidc.hub-a.example.com"
	const issuerB = "https://oidc.hub-b.example.com"

	pushA := federatedRobotShortName(repoPath, issuerA, false)
	pullA := federatedRobotShortName(repoPath, issuerA, true)
	pushB := federatedRobotShortName(repoPath, issuerB, false)
	pushSlash := federatedRobotShortName(repoPath, issuerA+"/", false)

	if pushA != "k8f892bb4ea_69631aa9e7d29c9f2ca2" {
		t.Fatalf("hub A push robot = %s", pushA)
	}
	if len(pushA) != 32 {
		t.Fatalf("push robot length = %d, want 32", len(pushA))
	}
	if pullA != pushA+"_pull" {
		t.Fatalf("hub A pull robot = %s", pullA)
	}
	if len(pullA) != 37 {
		t.Fatalf("pull robot length = %d, want 37", len(pullA))
	}
	if pushB != "k8dd674e216_69631aa9e7d29c9f2ca2" {
		t.Fatalf("hub B push robot = %s", pushB)
	}
	if !strings.HasPrefix(pushSlash, "k32279f031f_") {
		t.Fatalf("trailing-slash issuer robot = %s, want prefix k32279f031f_", pushSlash)
	}
	if pushSlash == pushA {
		t.Fatal("trailing slash on the issuer must select a different robot")
	}
	login := quayRobotLoginName("quay-organization", pushA)
	if login != "quay-organization+k8f892bb4ea_69631aa9e7d29c9f2ca2" {
		t.Fatalf("login name = %s", login)
	}
	namePattern := regexp.MustCompile(`^[a-z][a-z0-9_]{1,254}$`)
	if !namePattern.MatchString(pushA) || !namePattern.MatchString(pullA) {
		t.Fatalf("robot names must match Quay's short name pattern: %s %s", pushA, pullA)
	}
}

func TestApplicationPullRobotScope(t *testing.T) {
	// Hash input, byte for byte: "application\n" + namespace + "\n" + application name.
	// A repository path cannot contain a newline, so this cannot collide with one.
	const namespace = "image-controller-tenant"
	const application = "image-controller"
	const repoPath = "image-controller-tenant/image-controller"
	const issuer = "https://oidc.hub-a.example.com"

	scope := applicationPullRobotScope(namespace, application)
	if scope != "application\nimage-controller-tenant\nimage-controller" {
		t.Fatalf("application pull scope = %q", scope)
	}
	appRobot := federatedRobotShortName(scope, issuer, true)
	repoRobot := federatedRobotShortName(repoPath, issuer, true)
	if appRobot == repoRobot {
		t.Fatal("application pull robot name collided with the repository pull robot")
	}
	if !strings.HasSuffix(appRobot, "_pull") {
		t.Fatalf("application grant is pull only, got %s", appRobot)
	}
}

func TestRenderOIDCSubjectsTwoIssuersAndSharedIssuer(t *testing.T) {
	identities := []OIDCIdentity{
		{
			Issuer:                         "https://oidc.hub-a.example.com",
			SubjectTemplate:                "system:serviceaccount:{{.Namespace}}:{{.ServiceAccount}}",
			IntegrationTestSubjectTemplate: "system:serviceaccount:{{.Namespace}}:integration-test-{{.Application}}",
			Audiences:                      []string{"quay.example.com"},
		},
		{
			Issuer:          "https://oidc.hub-a.example.com",
			SubjectTemplate: "spiffe://example.org/ns/{{.Namespace}}/sa/{{.ServiceAccount}}",
			Audiences:       []string{"quay.example.com"},
		},
		{
			Issuer:          "https://oidc.hub-b.example.com",
			SubjectTemplate: "system:serviceaccount:{{.Namespace}}:{{.ServiceAccount}}",
			Audiences:       []string{"spoke.example.com"},
		},
	}

	component, integration, message, err := renderOIDCSubjects(
		identities,
		"image-controller-tenant",
		"build-pipeline-image-controller",
		"image-controller",
	)
	if err != nil {
		t.Fatal(err)
	}
	if message != "" {
		t.Fatalf("unexpected skip message %q", message)
	}
	if got := subjectsForIssuer(component, "https://oidc.hub-a.example.com"); len(got) != 2 {
		t.Fatalf("hub A component subjects = %#v", got)
	} else if !containsString(got, "system:serviceaccount:image-controller-tenant:build-pipeline-image-controller") ||
		!containsString(got, "spiffe://example.org/ns/image-controller-tenant/sa/build-pipeline-image-controller") {
		t.Fatalf("hub A subjects = %#v", got)
	}
	if got := subjectsForIssuer(component, "https://oidc.hub-b.example.com"); len(got) != 1 || got[0] != "system:serviceaccount:image-controller-tenant:build-pipeline-image-controller" {
		t.Fatalf("hub B component subjects = %#v", got)
	}
	if got := subjectsForIssuer(integration, "https://oidc.hub-a.example.com"); len(got) != 1 ||
		got[0] != "system:serviceaccount:image-controller-tenant:integration-test-image-controller" {
		t.Fatalf("integration subjects = %#v", got)
	}
	if got := subjectsForIssuer(integration, "https://oidc.hub-b.example.com"); len(got) != 0 {
		t.Fatalf("hub B has no integration template, got %#v", got)
	}
}

func TestRenderOIDCSubjectsSkipsMissingServiceAccount(t *testing.T) {
	identities := []OIDCIdentity{
		{
			Issuer:                         "https://oidc.example",
			SubjectTemplate:                "system:serviceaccount:{{.Namespace}}:{{.ServiceAccount}}",
			IntegrationTestSubjectTemplate: "fixed-integration-subject",
			Audiences:                      []string{"quay.example.com"},
		},
		{
			Issuer:          "https://oidc.example",
			SubjectTemplate: "fixed-build-subject",
			Audiences:       []string{"quay.example.com"},
		},
	}
	component, integration, message, err := renderOIDCSubjects(identities, "tenant", "", "app")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(message, "ServiceAccount") {
		t.Fatalf("message = %q, want a missing ServiceAccount skip", message)
	}
	componentSubjects := subjectsForIssuer(component, "https://oidc.example")
	if len(componentSubjects) != 1 || componentSubjects[0] != "fixed-build-subject" {
		t.Fatalf("component subjects = %#v", componentSubjects)
	}
	integrationSubjects := subjectsForIssuer(integration, "https://oidc.example")
	if len(integrationSubjects) != 1 || integrationSubjects[0] != "fixed-integration-subject" {
		t.Fatalf("integration subjects = %#v", integrationSubjects)
	}
}

func TestRenderOIDCSubjectsDoesNotReuseComponentServiceAccountForIntegrationTest(t *testing.T) {
	identities := []OIDCIdentity{{
		Issuer:                         "https://oidc.example",
		SubjectTemplate:                "system:serviceaccount:{{.Namespace}}:{{.ServiceAccount}}",
		IntegrationTestSubjectTemplate: "system:serviceaccount:{{.Namespace}}:{{.ServiceAccount}}",
		Audiences:                      []string{"quay.example.com"},
	}}
	component, integration, message, err := renderOIDCSubjects(
		identities,
		"tenant",
		"build-pipeline-comp",
		"app",
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(subjectsForIssuer(component, "https://oidc.example")) != 1 {
		t.Fatal("component subject should render")
	}
	if len(integration) != 0 {
		t.Fatalf("integration template must not receive the component service account, got %#v", integration)
	}
	if !strings.Contains(message, "integration-test") || !strings.Contains(message, "ServiceAccount") {
		t.Fatalf("message = %q", message)
	}
}

func TestLoadOIDCIdentities(t *testing.T) {
	if got, err := LoadOIDCIdentities(""); err != nil || got != nil {
		t.Fatalf("empty path = %#v, %v", got, err)
	}
	if got, err := LoadOIDCIdentities(filepath.Join(t.TempDir(), "missing.yaml")); err != nil || got != nil {
		t.Fatalf("missing file = %#v, %v", got, err)
	}

	emptyPath := filepath.Join(t.TempDir(), "empty.yaml")
	if err := os.WriteFile(emptyPath, []byte(" \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := LoadOIDCIdentities(emptyPath); err != nil || got != nil {
		t.Fatalf("empty file = %#v, %v", got, err)
	}

	path := filepath.Join(t.TempDir(), "identities.yaml")
	content := []byte(`
identities:
  - issuer: https://oidc.hub-a.example.com
    subjectTemplate: "system:serviceaccount:{{.Namespace}}:{{.ServiceAccount}}"
    integrationTestSubjectTemplate: "system:serviceaccount:{{.Namespace}}:integration-test-{{.Application}}"
    audiences: ["quay.example.com"]
  - issuer: https://oidc.hub-a.example.com
    subjectTemplate: "spiffe://example.org/ns/{{.Namespace}}/sa/{{.ServiceAccount}}"
    audiences: ["quay.example.com"]
  - issuer: https://oidc.hub-b.example.com
    subjectTemplate: "system:serviceaccount:{{.Namespace}}:{{.ServiceAccount}}"
    audiences: ["spoke.example.com"]
`)
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := LoadOIDCIdentities(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("identities = %d", len(got))
	}
	if got[0].Issuer != "https://oidc.hub-a.example.com" || got[1].Issuer != got[0].Issuer || got[2].Issuer != "https://oidc.hub-b.example.com" {
		t.Fatalf("issuers = %#v", got)
	}
	component, integration, message, err := renderOIDCSubjects(got, "ns", "build-pipeline-comp", "app")
	if err != nil || message != "" {
		t.Fatalf("render loaded file: %v %q", err, message)
	}
	if len(subjectsForIssuer(component, "https://oidc.hub-a.example.com")) != 2 {
		t.Fatal("loaded file should render two subjects on one issuer")
	}
	if len(subjectsForIssuer(integration, "https://oidc.hub-a.example.com")) != 1 {
		t.Fatal("loaded file should render the integration-test subject")
	}
}

func subjectsForIssuer(subjects []renderedOIDCSubject, issuer string) []string {
	var got []string
	for _, subject := range subjects {
		if subject.Issuer == issuer {
			got = append(got, subject.Subject)
		}
	}
	return got
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
