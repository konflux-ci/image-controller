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

	irv1alpha1 "github.com/konflux-ci/image-controller/api/konflux/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
	if _, err := LoadOIDCIdentities(filepath.Join(t.TempDir(), "missing.yaml")); err == nil || !strings.Contains(err.Error(), "read oidc identities file") {
		t.Fatalf("missing file err = %v", err)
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

func TestValidateOIDCIdentity(t *testing.T) {
	valid := OIDCIdentity{
		Issuer:          "https://oidc.example",
		SubjectTemplate: "fixed-subject",
		Audiences:       []string{"quay"},
	}
	if err := validateOIDCIdentity(0, valid); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		in   OIDCIdentity
		want string
	}{
		{name: "missing issuer", in: OIDCIdentity{SubjectTemplate: "x", Audiences: []string{"a"}}, want: "issuer is required"},
		{name: "bad issuer scheme", in: OIDCIdentity{Issuer: "oidc.example", SubjectTemplate: "x", Audiences: []string{"a"}}, want: "http:// or https://"},
		{name: "missing audiences", in: OIDCIdentity{Issuer: "https://oidc.example", SubjectTemplate: "x"}, want: "audiences are required"},
		{name: "empty audience", in: OIDCIdentity{Issuer: "https://oidc.example", SubjectTemplate: "x", Audiences: []string{""}}, want: "non-empty string"},
		{name: "no templates", in: OIDCIdentity{Issuer: "https://oidc.example", Audiences: []string{"a"}}, want: "subjectTemplate or integrationTestSubjectTemplate"},
		{name: "bad subject template", in: OIDCIdentity{Issuer: "https://oidc.example", SubjectTemplate: "{{.Bad", Audiences: []string{"a"}}, want: "subjectTemplate"},
		{name: "bad integration template", in: OIDCIdentity{Issuer: "https://oidc.example", IntegrationTestSubjectTemplate: "{{.Bad", Audiences: []string{"a"}}, want: "integrationTestSubjectTemplate"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateOIDCIdentity(0, tc.in)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestFederationEntries(t *testing.T) {
	got, err := federationEntries([]renderedOIDCSubject{
		{Issuer: "https://b", Subject: "two", Audiences: []string{"quay"}},
		{Issuer: "https://a", Subject: "one", Audiences: []string{"quay"}},
		{Issuer: "https://a", Subject: "one", Audiences: []string{"quay"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Issuer != "https://a" || got[1].Issuer != "https://b" {
		t.Fatalf("got = %#v", got)
	}

	_, err = federationEntries([]renderedOIDCSubject{
		{Issuer: "https://a", Subject: "one", Audiences: []string{"a"}},
		{Issuer: "https://a", Subject: "one", Audiences: []string{"b"}},
	})
	if err == nil || !strings.Contains(err.Error(), "conflicting audiences") {
		t.Fatalf("err = %v", err)
	}
}

func TestLoadOIDCIdentitiesValidationErrors(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bad.yaml")
	if err := os.WriteFile(path, []byte(`
identities:
  - issuer: not-a-url
    subjectTemplate: "x"
    audiences: ["quay"]
`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := LoadOIDCIdentities(path)
	if err == nil || !strings.Contains(err.Error(), "http:// or https://") {
		t.Fatalf("err = %v", err)
	}

	badYAML := filepath.Join(t.TempDir(), "parse.yaml")
	if err := os.WriteFile(badYAML, []byte("identities: ["), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = LoadOIDCIdentities(badYAML)
	if err == nil || !strings.Contains(err.Error(), "parse oidc identities file") {
		t.Fatalf("err = %v", err)
	}

	unknown := filepath.Join(t.TempDir(), "unknown.yaml")
	if err := os.WriteFile(unknown, []byte("identities:\n  - issuer: https://oidc.example\n    subjectTemplate: x\n    audiences: [quay]\n    typo: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = LoadOIDCIdentities(unknown)
	if err == nil || !strings.Contains(err.Error(), "parse oidc identities file") {
		t.Fatalf("unknown field err = %v", err)
	}

	conflict := filepath.Join(t.TempDir(), "conflict.yaml")
	if err := os.WriteFile(conflict, []byte(`
identities:
  - issuer: https://oidc.example
    subjectTemplate: fixed
    audiences: ["a"]
  - issuer: https://oidc.example
    subjectTemplate: fixed
    audiences: ["b"]
`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = LoadOIDCIdentities(conflict)
	if err == nil || !strings.Contains(err.Error(), "conflicting audiences") {
		t.Fatalf("conflict err = %v", err)
	}
}

func TestComponentNameFromImageRepository(t *testing.T) {
	ir := &irv1alpha1.ImageRepository{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{
		ComponentNameLabelName:         "new",
		ComponentNameLabelNameOldModel: "old",
	}}}
	if got := componentNameFromImageRepository(ir, false); got != "new" {
		t.Fatalf("new group = %s", got)
	}
	if got := componentNameFromImageRepository(ir, true); got != "old" {
		t.Fatalf("old group = %s", got)
	}
}

func TestOIDCSettingsNilAndDisableLongLived(t *testing.T) {
	var nilSettings *OIDCSettings
	nilSettings.SetIdentities([]OIDCIdentity{{Issuer: "https://x"}})
	nilSettings.SetDisableLongLivedRobotSecrets(true)
	if nilSettings.Identities() != nil {
		t.Fatal("nil settings Identities should be nil")
	}
	if nilSettings.DisableLongLivedRobotSecrets() {
		t.Fatal("nil settings DisableLongLivedRobotSecrets should be false")
	}

	settings := &OIDCSettings{}
	settings.SetDisableLongLivedRobotSecrets(true)
	if !settings.DisableLongLivedRobotSecrets() {
		t.Fatal("expected disable flag true")
	}
	settings.SetDisableLongLivedRobotSecrets(false)
	if settings.DisableLongLivedRobotSecrets() {
		t.Fatal("expected disable flag false")
	}

	r := &ImageRepositoryReconciler{}
	if r.longLivedRobotSecretsDisabled() {
		t.Fatal("nil OIDC should report long-lived secrets enabled")
	}
	r.OIDC = settings
	settings.SetDisableLongLivedRobotSecrets(true)
	if !r.longLivedRobotSecretsDisabled() {
		t.Fatal("expected longLivedRobotSecretsDisabled true")
	}
	if r.oidcIdentities() != nil {
		t.Fatal("empty settings should yield nil identities")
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
