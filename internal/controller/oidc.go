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

/*
OIDC federation glossary.

A build subject is the Kubernetes identity of a component's build pipeline.
The identities file renders it from subjectTemplate, usually as
system:serviceaccount:<namespace>:build-pipeline-<component>. That string is
what Quay accepts in a token for the push robot and the pull robot. It is not
the integration-test identity.

Identities

	Issuer                    The OIDC issuer URL, matched exactly.
	                          https://issuer.example and https://issuer.example/
	                          are different issuers.
	Subject                   The exact sub claim Quay must accept. Quay does
	                          not treat it as a pattern.
	Build subject             The subject rendered from subjectTemplate for a
	                          component build. The template receives the
	                          namespace and, when the ImageRepository is linked
	                          to a component, the ServiceAccount
	                          build-pipeline-<component>.
	Integration-test subject  The subject rendered from
	                          integrationTestSubjectTemplate. The template
	                          receives the namespace and the application label.
	                          It does not receive the build ServiceAccount.
	Audience                  An aud value Quay must accept with that issuer
	                          and subject. The controller always sends this list.
	Identity                  One entry in the identities file: an issuer, the
	                          two subject templates, and the audiences. Several
	                          identities may share an issuer.
	Identities file           The YAML given by --oidc-identities-file. An empty
	                          flag or an empty file means no federation. A
	                          configured path that cannot be read is an error.

Quay objects

	Image path                The Quay repository path after the organization,
	                          such as tenant/component. This is imageName in the
	                          plan. It is not the ImageRepository object name.
	Robot                     A Quay robot account. Its short name is k, the
	                          issuer hash, _, and the scope hash, plus _pull for
	                          a pull robot. The login Quay shows is
	                          <organization>+<short name>.
	Push robot                The robot for one issuer and this image path, with
	                          write permission. Its federation document holds the
	                          build subjects.
	Pull robot                The same issuer and image path, with read
	                          permission and the same build subjects. The _pull
	                          suffix distinguishes it from the push robot.
	Application pull robot    One read-only robot per issuer and application
	                          label. Its federation document holds that
	                          application's integration-test subject. Every
	                          ImageRepository with that label shares it.
	Federation document       The list Quay stores on a robot: issuer, subject,
	                          and audiences. This is what a token is matched
	                          against.
	Grant                     A repository permission: the robot's read or write
	                          role on one Quay repository. A robot can have a
	                          grant without being the right robot for this
	                          reconcile, and a robot account can exist after its
	                          grant is removed.
	api_scopes                Quay management-API scopes stored on a federation
	                          binding. The controller never sends them. A stored
	                          list means the binding is broader than the
	                          registry-only policy.

Names and hashes

	Issuer hash               The first 10 hex characters of SHA-256 of the
	                          issuer string. It is the first part of the robot
	                          name.
	Scope                     The value hashed into the second part of the robot
	                          name. For a push or pull robot it is the image
	                          path. For an application robot it is application,
	                          the namespace, and the application name, separated
	                          by newlines.
	Scope hash                The first 20 hex characters of SHA-256 of that
	                          scope. "Scope hash is this image path" means the
	                          hash in the robot name equals the hash of the
	                          image path being reconciled.
	Namespace pull robot      The existing components-namespace-pull account. It
	                          is not federated and is not named with these hashes.
	Legacy robot              An older robot whose name has a random suffix. It
	                          does not match the hash pattern, so federation
	                          reconcile ignores it.

Reconcile inputs

	Plan                      The federation this reconcile wants for one
	                          ImageRepository: the image path, the application
	                          label, the build subjects grouped by issuer, and
	                          the integration-test subjects for this application
	                          only.
	Sibling                   Another ImageRepository in the same namespace whose
	                          Quay path is the same. Its build subject is added
	                          to the shared push and pull robots, and its
	                          application label keeps the application pull grant,
	                          only after that sibling has a finalizer and is not
	                          being deleted.
	Shared path               Another provisioned ImageRepository on this image
	                          path that is not being deleted. Deleting one
	                          repository rewrites a repository robot from the
	                          build subjects that remain for its issuer, and
	                          deletes the robot when none remain.
	Component link            The component label on the ImageRepository. While
	                          it is present, the build subject uses
	                          build-pipeline-<component>.
	Application label         appstudio.redhat.com/application. It selects which
	                          application pull robot receives read access on this
	                          path.
	Finalizer                 The ImageRepository finalizer added when
	                          provisioning finishes. A sibling without it is
	                          still waiting for its Component, so it does not
	                          contribute a build subject.
	Provisioned repository    The image path recorded at creation in
	                          build.konflux-ci.dev/provisioned-repository.
	                          Reconcile prefers a valid status URL, then this
	                          annotation, then the spec name.
	OIDC status               status.credentials.oidc-issuers, oidc-application,
	                          and oidc-message. They record what the last
	                          successful reconcile applied. The next reconcile
	                          does not read them to decide which robot to delete.
*/

package controllers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"text/template"

	"gopkg.in/yaml.v3"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"

	irv1alpha1 "github.com/konflux-ci/image-controller/api/konflux/v1alpha1"
	imagerepositoryv1alpha1 "github.com/konflux-ci/image-controller/api/v1alpha1" // remove after fully migrated to new group
	l "github.com/konflux-ci/image-controller/pkg/logs"
	"github.com/konflux-ci/image-controller/pkg/quay"
)

// OIDCIdentity is one configured issuer. Several identities may share an issuer
// and differ only in the rendered subject. Each identity is one federation entry.
// Kubernetes workload identity and SPIFFE/SPIRE are templates in this config,
// not code branches.
type OIDCIdentity struct {
	// Issuer is matched byte for byte. A trailing slash is a different issuer.
	Issuer string `yaml:"issuer"`
	// SubjectTemplate renders the component build subject.
	// Data: .Namespace and, when the repository is linked to a component,
	// .ServiceAccount set to getComponentSaName (build-pipeline-<component>).
	// Rendered with missingkey=error. A template with no variables is a fixed subject.
	SubjectTemplate string `yaml:"subjectTemplate"`
	// IntegrationTestSubjectTemplate renders the application pull subject.
	// It is not the component build template. Data is .Namespace and .Application
	// (the appstudio.redhat.com/application label). .ServiceAccount is not set,
	// so a copy of the component template fails closed instead of trusting the build identity.
	IntegrationTestSubjectTemplate string `yaml:"integrationTestSubjectTemplate"`
	// Audiences are always sent to Quay. Quay defaults an omitted list to ["quay"],
	// which rejects a Kubernetes or SPIFFE token.
	Audiences []string `yaml:"audiences"`
}

// oidcIdentitiesFile is the YAML document read from --oidc-identities-file.
type oidcIdentitiesFile struct {
	Identities []OIDCIdentity `yaml:"identities"`
}

// OIDCSettings is the cluster-wide federation configuration shared by both
// API group reconcilers. Do not copy the struct; the mutex must not be copied.
type OIDCSettings struct {
	mu         sync.RWMutex
	identities []OIDCIdentity
}

// SetIdentities replaces the configured identities. Nil means no federation.
func (s *OIDCSettings) SetIdentities(identities []OIDCIdentity) {
	if s == nil {
		return
	}
	cloned := cloneOIDCIdentities(identities)
	s.mu.Lock()
	s.identities = cloned
	s.mu.Unlock()
}

// Identities returns a copy of the configured identities.
func (s *OIDCSettings) Identities() []OIDCIdentity {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return cloneOIDCIdentities(s.identities)
}

// cloneOIDCIdentities copies identities and their audience slices.
// A nil input stays nil so "no federation" is distinct from an empty list.
func cloneOIDCIdentities(identities []OIDCIdentity) []OIDCIdentity {
	if identities == nil {
		return nil
	}
	cloned := make([]OIDCIdentity, len(identities))
	for i, identity := range identities {
		cloned[i] = identity
		if identity.Audiences != nil {
			cloned[i].Audiences = append([]string(nil), identity.Audiences...)
		}
	}
	return cloned
}

// LoadOIDCIdentities reads the --oidc-identities-file YAML.
// An empty path or an explicitly empty file yields no identities and no error.
// A configured path that cannot be read is an error so startup fails instead of
// treating a missing mount as "delete every federated robot".
func LoadOIDCIdentities(path string) ([]OIDCIdentity, error) {
	if path == "" {
		return nil, nil
	}
	// The path is the operator flag, not request input.
	// #nosec G304 -- operator config path from --oidc-identities-file, not request input
	data, err := os.ReadFile(path) //nolint:gosec
	if err != nil {
		return nil, fmt.Errorf("read oidc identities file: %w", err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, nil
	}
	var file oidcIdentitiesFile
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&file); err != nil {
		return nil, fmt.Errorf("parse oidc identities file: %w", err)
	}
	if len(file.Identities) == 0 {
		return nil, nil
	}
	for i, identity := range file.Identities {
		if err := validateOIDCIdentity(i, identity); err != nil {
			return nil, err
		}
	}
	if err := validateOIDCIdentitySet(file.Identities); err != nil {
		return nil, err
	}
	return file.Identities, nil
}

// validateOIDCIdentitySet rejects the same issuer and subject template when the
// audience lists differ. Load time catches that so reconcile does not fail on every pass.
func validateOIDCIdentitySet(identities []OIDCIdentity) error {
	type subjectKey struct {
		issuer  string
		subject string
	}
	seen := map[subjectKey][]string{}
	check := func(index int, issuer, subject, field string, audiences []string) error {
		if subject == "" {
			return nil
		}
		key := subjectKey{issuer: issuer, subject: field + "\n" + subject}
		if previous, ok := seen[key]; ok && !slices.Equal(previous, audiences) {
			return fmt.Errorf("identities[%d]: issuer %s %s has conflicting audiences", index, issuer, field)
		}
		seen[key] = append([]string(nil), audiences...)
		return nil
	}
	for i, identity := range identities {
		if err := check(i, identity.Issuer, identity.SubjectTemplate, "subjectTemplate", identity.Audiences); err != nil {
			return err
		}
		if err := check(i, identity.Issuer, identity.IntegrationTestSubjectTemplate, "integrationTestSubjectTemplate", identity.Audiences); err != nil {
			return err
		}
	}
	return nil
}

// validateOIDCIdentity checks one identity's issuer, audiences, and templates.
func validateOIDCIdentity(index int, identity OIDCIdentity) error {
	if identity.Issuer == "" {
		return fmt.Errorf("identities[%d]: issuer is required", index)
	}
	if !strings.HasPrefix(identity.Issuer, "http://") && !strings.HasPrefix(identity.Issuer, "https://") {
		return fmt.Errorf("identities[%d]: issuer must start with http:// or https://", index)
	}
	if len(identity.Audiences) == 0 {
		return fmt.Errorf("identities[%d]: audiences are required", index)
	}
	if slices.Contains(identity.Audiences, "") {
		return fmt.Errorf("identities[%d]: audience must be a non-empty string", index)
	}
	if identity.SubjectTemplate != "" {
		if _, err := template.New("subject").Option("missingkey=error").Parse(identity.SubjectTemplate); err != nil {
			return fmt.Errorf("identities[%d]: subjectTemplate: %w", index, err)
		}
	}
	if identity.IntegrationTestSubjectTemplate != "" {
		if _, err := template.New("integrationTestSubject").Option("missingkey=error").Parse(identity.IntegrationTestSubjectTemplate); err != nil {
			return fmt.Errorf("identities[%d]: integrationTestSubjectTemplate: %w", index, err)
		}
	}
	if identity.SubjectTemplate == "" && identity.IntegrationTestSubjectTemplate == "" {
		return fmt.Errorf("identities[%d]: subjectTemplate or integrationTestSubjectTemplate is required", index)
	}
	return nil
}

// applicationPullRobotScopePrefix is the first line of an application pull robot hash input.
// The line ends with a newline. Repository paths cannot contain a newline, so this
// input cannot collide with a repository path.
const applicationPullRobotScopePrefix = "application\n"

// applicationPullRobotScope is the hash input for one application's integration-test pull robot.
//
// Byte layout, with no normalization and no trimming:
//
//	"application\n" + namespace + "\n" + applicationName
//
// Example: application\nimage-controller-tenant\nimage-controller
//
// Repository robots hash the repository path (the image URL path after the organization
// segment, such as image-controller-tenant/image-controller). That path is a single line.
// The leading "application\n" marker makes the two inputs unequal for every namespace
// and application name.
func applicationPullRobotScope(namespace, applicationName string) string {
	return applicationPullRobotScopePrefix + namespace + "\n" + applicationName
}

// federatedRobotShortName is the Quay robot short name for one issuer and one scope.
// scope is either the repository path or applicationPullRobotScope.
// issuer is the exact issuer string. The subject is not part of the name.
//
//	k + hex(sha256(issuer))[:10] + "_" + hex(sha256(scope))[:20] [+ "_pull"]
//
// A push name is 32 characters. A pull name is 37. Both match ^[a-z][a-z0-9_]{1,254}$.
// The login name is {org}+{shortName}. Status stores the short name of the legacy
// random-suffix robot, not this name. Permission URLs and docker/exchange basic auth
// use the login name. Federation calls pass the short name; QuayClient strips a login name.
func federatedRobotShortName(scope, issuer string, isPull bool) string {
	name := "k" + oidcIssuerHash(issuer) + "_" + oidcScopeHash(scope)
	if isPull {
		name += "_pull"
	}
	return name
}

// oidcIssuerHash is the issuer portion of a federated robot name.
// It is hex(sha256(issuer))[:10].
func oidcIssuerHash(issuer string) string {
	sum := sha256.Sum256([]byte(issuer))
	return hex.EncodeToString(sum[:5])
}

// oidcScopeHash is the scope portion of a federated robot name.
// It is hex(sha256(scope))[:20]. scope is the Quay path or applicationPullRobotScope.
func oidcScopeHash(scope string) string {
	sum := sha256.Sum256([]byte(scope))
	return hex.EncodeToString(sum[:10])
}

// parsedFederatedRobot is a robot name produced by federatedRobotShortName.
// Legacy random-suffix robots do not parse.
type parsedFederatedRobot struct {
	shortName  string
	issuerHash string
	scopeHash  string
}

// parseFederatedRobotName accepts a robot short name or this organization's org+short
// login name. A user account is ignored. A login whose organization is not
// organization is ignored, so a foreign principal cannot select a robot here.
func parseFederatedRobotName(organization, name string, isRobot bool) (parsedFederatedRobot, bool) {
	if !isRobot || organization == "" || name == "" {
		return parsedFederatedRobot{}, false
	}
	shortName := name
	plus := strings.LastIndex(name, "+")
	if plus >= 0 {
		if name[:plus] != organization {
			return parsedFederatedRobot{}, false
		}
		shortName = name[plus+1:]
	}
	body := strings.TrimSuffix(shortName, "_pull")
	if len(body) != 32 || !strings.HasPrefix(body, "k") || body[11] != '_' {
		return parsedFederatedRobot{}, false
	}
	issuerHash := body[1:11]
	scopeHash := body[12:]
	if !isLowerHex(issuerHash) || !isLowerHex(scopeHash) {
		return parsedFederatedRobot{}, false
	}
	return parsedFederatedRobot{
		shortName:  shortName,
		issuerHash: issuerHash,
		scopeHash:  scopeHash,
	}, true
}

// isLowerHex reports whether every byte is a lowercase hexadecimal digit.
func isLowerHex(value string) bool {
	for _, char := range value {
		if char < '0' || (char > '9' && char < 'a') || char > 'f' {
			return false
		}
	}
	return value != ""
}

// quayRobotLoginName is the username Quay expects in permission URLs and in
// docker or token-exchange basic auth. The organization is not part of the short name.
func quayRobotLoginName(organization, shortName string) string {
	return organization + "+" + shortName
}

// renderedOIDCSubject is one federation entry after template rendering.
// Issuer, subject, and audiences are the values sent to Quay.
type renderedOIDCSubject struct {
	Issuer    string
	Subject   string
	Audiences []string
}

// oidcIdentities returns the configured identities. A nil OIDC settings pointer means none.
func (r *ImageRepositoryReconciler) oidcIdentities() []OIDCIdentity {
	if r.OIDC == nil {
		return nil
	}
	return r.OIDC.Identities()
}

// reconcileOIDCFederation ensures one push robot and one pull robot per issuer for
// the repository, plus one application pull robot per issuer for the integration-test
// subject. Legacy random-suffix robots and the namespace pull robot are not federated.
//
// Robots to remove are chosen by comparing Quay grants with the ImageRepositories
// that still exist. status.credentials.oidc-issuers records the issuers this
// reconcile applied. A later reconcile does not read it to decide what to delete.
func (r *ImageRepositoryReconciler) reconcileOIDCFederation(ctx context.Context, imageRepository *irv1alpha1.ImageRepository) error {
	identities := r.oidcIdentities()
	imageName, _ := r.getQuayImageNameAndURL(imageRepository, r.IsOldGroup)
	application := imageRepository.Labels[ApplicationNameLabelName]
	scopes, err := r.federationScopes(ctx, imageRepository, imageName, false)
	if err != nil {
		return err
	}

	var plan oidcIssuerPlan
	if len(identities) > 0 {
		plan, err = r.desiredOIDCFederation(ctx, imageRepository, imageName, application, identities)
		if err != nil {
			return err
		}
	}
	// Revoke before provisioning. A failed replacement must not leave a removed
	// issuer or application grant in place until the next successful ensure.
	if err := r.revokeUnmatchedFederatedRobots(ctx, imageRepository, scopes, plan, false); err != nil {
		return err
	}
	if len(identities) == 0 {
		imageRepository.Status.Credentials.OIDCIssuers = nil
		imageRepository.Status.Credentials.OIDCMessage = ""
		imageRepository.Status.Credentials.OIDCApplication = ""
		return nil
	}
	applied, appliedApp, err := r.applyOIDCFederation(ctx, imageRepository, plan)
	if err != nil {
		return err
	}
	recordOIDCStatus(imageRepository, applied, plan.message, appliedApp)
	return nil
}

// oidcIssuerPlan is the federation this reconcile wants for one ImageRepository.
// It is computed once. Later steps apply it and remove Quay grants that are not
// in it. They do not render templates or list sibling repositories again.
type oidcIssuerPlan struct {
	// imageName is the Quay repository path, such as tenant/component.
	// Push and pull robot names are a hash of this path and the issuer, and
	// permission calls use the same path. The ImageRepository object name is not the path.
	imageName string
	// application is the current appstudio.redhat.com/application label.
	// It names the application pull robot. An empty label means this reconcile
	// has no application scope.
	application string
	// message is skipped-template text from rendering, such as a missing component
	// service account. It is written to status.credentials.oidc-message and does
	// not affect Quay calls.
	message string
	// componentByIssuer holds build subjects grouped by issuer, including subjects
	// from other ImageRepositories on the same Quay URL. A non-empty list is the
	// push and pull federation for that issuer. Merging siblings stops one
	// repository from replacing the other's build identity.
	componentByIssuer map[string][]renderedOIDCSubject
	// integrationByIssuer holds integration-test subjects for this repository's
	// application only. A non-empty list together with application is the read-only
	// federation for the application pull robot. The application robot is shared
	// by the application label, not by the Quay URL.
	integrationByIssuer map[string][]renderedOIDCSubject
	// issuers is the sorted list of issuers that have a component subject or an
	// integration subject. The apply loop walks this once. A robot whose issuer
	// is absent here is removed by comparing its name with the Quay grants.
	issuers []string
}

// desiredOIDCFederation renders component and integration subjects. Component
// subjects from other ImageRepositories on the same Quay URL are included.
func (r *ImageRepositoryReconciler) desiredOIDCFederation(ctx context.Context, imageRepository *irv1alpha1.ImageRepository, imageName, application string, identities []OIDCIdentity) (oidcIssuerPlan, error) {
	serviceAccount := ""
	if isComponentLinked(imageRepository, r.IsOldGroup) {
		serviceAccount = getComponentSaName(componentNameFromImageRepository(imageRepository, r.IsOldGroup))
	}
	componentSubjects, integrationSubjects, message, err := renderOIDCSubjects(identities, imageRepository.Namespace, serviceAccount, application)
	if err != nil {
		return oidcIssuerPlan{}, err
	}
	componentSubjects, err = r.componentSubjectsForImage(ctx, imageRepository, imageName, identities, componentSubjects)
	if err != nil {
		return oidcIssuerPlan{}, err
	}
	componentByIssuer := groupOIDCSubjects(componentSubjects)
	integrationByIssuer := groupOIDCSubjects(integrationSubjects)
	issuerSet := map[string]struct{}{}
	for issuer := range componentByIssuer {
		issuerSet[issuer] = struct{}{}
	}
	for issuer := range integrationByIssuer {
		issuerSet[issuer] = struct{}{}
	}
	return oidcIssuerPlan{
		imageName:           imageName,
		application:         application,
		message:             message,
		componentByIssuer:   componentByIssuer,
		integrationByIssuer: integrationByIssuer,
		issuers:             sortedKeys(issuerSet),
	}, nil
}

// applyOIDCFederation ensures robots for issuers that still have subjects.
// Grants that no longer match are removed by revokeUnmatchedFederatedRobots.
func (r *ImageRepositoryReconciler) applyOIDCFederation(ctx context.Context, imageRepository *irv1alpha1.ImageRepository, plan oidcIssuerPlan) ([]string, string, error) {
	applied := make([]string, 0, len(plan.issuers))
	appliedApp := ""
	for _, issuer := range plan.issuers {
		kept, applicationApplied, err := r.applyIssuerFederation(ctx, imageRepository, plan, issuer)
		if err != nil {
			return nil, "", err
		}
		if applicationApplied {
			appliedApp = plan.application
		}
		if kept {
			applied = append(applied, issuer)
		}
	}
	return applied, appliedApp, nil
}

// applyIssuerFederation reports whether the issuer is still applied, and whether
// this reconcile used the current application label for an application pull robot.
func (r *ImageRepositoryReconciler) applyIssuerFederation(ctx context.Context, imageRepository *irv1alpha1.ImageRepository, plan oidcIssuerPlan, issuer string) (bool, bool, error) {
	kept := false
	componentSubjects := plan.componentByIssuer[issuer]
	if len(componentSubjects) > 0 {
		pushName := federatedRobotShortName(plan.imageName, issuer, false)
		pullName := federatedRobotShortName(plan.imageName, issuer, true)
		if err := r.ensureFederatedRobot(ctx, pushName, plan.imageName, true, componentSubjects); err != nil {
			return false, false, err
		}
		if err := r.ensureFederatedRobot(ctx, pullName, plan.imageName, false, componentSubjects); err != nil {
			return false, false, err
		}
		kept = true
	}

	integrationSubjects := plan.integrationByIssuer[issuer]
	if len(integrationSubjects) > 0 && plan.application != "" {
		appRobot := federatedRobotShortName(applicationPullRobotScope(imageRepository.Namespace, plan.application), issuer, true)
		if err := r.ensureFederatedRobot(ctx, appRobot, plan.imageName, false, integrationSubjects); err != nil {
			return false, false, err
		}
		return true, true, nil
	}
	return kept, false, nil
}

// federationScopes is the set of scope hashes that still belong to live
// ImageRepositories in the namespace. Robot removal compares Quay names with this set.
type federationScopes struct {
	imageName                  string
	namespace                  string
	imageScope                 string
	pathApplications           []string
	namespaceApplicationScopes map[string]struct{}
	namespaceImageScopes       map[string]struct{}
	sharedPath                 bool
}

// federationScopes lists ImageRepositories in the namespace. excludeSelf omits
// the repository being deleted, so its label is not treated as still live.
// sharedPath is set only when another repository has finished provisioning and
// is not being deleted. A nil client sees only this repository.
func (r *ImageRepositoryReconciler) federationScopes(ctx context.Context, imageRepository *irv1alpha1.ImageRepository, imageName string, excludeSelf bool) (federationScopes, error) {
	scopes := federationScopes{
		imageName:                  imageName,
		namespace:                  imageRepository.Namespace,
		imageScope:                 oidcScopeHash(imageName),
		namespaceApplicationScopes: map[string]struct{}{},
		namespaceImageScopes:       map[string]struct{}{},
	}
	if !excludeSelf {
		recordFederationScope(&scopes, imageRepository, imageName, true)
	}
	if r.Client == nil {
		return scopes, nil
	}

	_, imageURL := r.getQuayImageNameAndURL(imageRepository, r.IsOldGroup)
	visit := func(other *irv1alpha1.ImageRepository, isOldGroup bool) {
		if other.Name == imageRepository.Name && other.Namespace == imageRepository.Namespace && isOldGroup == r.IsOldGroup {
			return
		}
		otherName, otherURL := r.getQuayImageNameAndURL(other, isOldGroup)
		samePath := otherURL == imageURL || otherName == imageName
		readyPath := samePath && federatedSiblingReady(other, isOldGroup)
		if readyPath {
			scopes.sharedPath = true
		}
		// An unprovisioned or deleting sibling still records its application so
		// the account is not deleted, but it does not keep this path's read grant.
		recordFederationScope(&scopes, other, otherName, readyPath)
	}

	list := &irv1alpha1.ImageRepositoryList{}
	if err := r.Client.List(ctx, list, &client.ListOptions{Namespace: imageRepository.Namespace}); err != nil {
		return federationScopes{}, err
	}
	for i := range list.Items {
		visit(&list.Items[i], false)
	}
	oldList := &imagerepositoryv1alpha1.ImageRepositoryList{}
	if err := r.Client.List(ctx, oldList, &client.ListOptions{Namespace: imageRepository.Namespace}); err != nil {
		return federationScopes{}, err
	}
	for i := range oldList.Items {
		converted := convertAppstudioToKonflux(&oldList.Items[i])
		if converted == nil {
			continue
		}
		visit(converted, true)
	}
	return scopes, nil
}

// recordFederationScope adds one repository's image path and application label.
// samePath means a provisioned, non-deleting repository on the Quay path being
// reconciled still carries this application label. The image path and the
// application scope are recorded either way.
func recordFederationScope(scopes *federationScopes, imageRepository *irv1alpha1.ImageRepository, imageName string, samePath bool) {
	if imageName != "" {
		scopes.namespaceImageScopes[oidcScopeHash(imageName)] = struct{}{}
	}
	application := imageRepository.Labels[ApplicationNameLabelName]
	if application == "" {
		return
	}
	scopes.namespaceApplicationScopes[oidcScopeHash(applicationPullRobotScope(imageRepository.Namespace, application))] = struct{}{}
	if !samePath {
		return
	}
	for _, existing := range scopes.pathApplications {
		if existing == application {
			return
		}
	}
	scopes.pathApplications = append(scopes.pathApplications, application)
}

// revokeUnmatchedFederatedRobots removes federated grants whose scope hash and
// issuer hash are not both still expected. continueOnError keeps going so one
// Quay failure does not skip later robots. The caller returns that error.
func (r *ImageRepositoryReconciler) revokeUnmatchedFederatedRobots(ctx context.Context, imageRepository *irv1alpha1.ImageRepository, scopes federationScopes, plan oidcIssuerPlan, continueOnError bool) error {
	componentIssuers := issuerHashes(plan.componentByIssuer)
	integrationGrants, err := r.integrationGrantKeys(scopes, plan)
	if err != nil {
		return err
	}
	configured := configuredIssuerHashes(r.oidcIdentities())
	grants, err := r.federatedRepositoryGrants(scopes.imageName)
	if err != nil {
		return err
	}
	remaining := []renderedOIDCSubject{}
	if continueOnError && scopes.sharedPath {
		remaining, err = r.componentSubjectsForImage(ctx, imageRepository, scopes.imageName, r.oidcIdentities(), nil)
		if err != nil {
			return err
		}
	}

	var revokeErr error
	for _, robot := range grants {
		err = r.revokeUnmatchedFederatedRobot(ctx, scopes, robot, componentIssuers, integrationGrants, configured, continueOnError && scopes.sharedPath, remaining)
		if err == nil {
			continue
		}
		if !continueOnError {
			return err
		}
		revokeErr = err
	}
	return revokeErr
}

// revokeUnmatchedFederatedRobot applies the keep, unlink, or delete decision for one grant.
// keepSharedRepositoryRobots rewrites a shared Quay path's repository robots from the
// provisioned ImageRepositories that remain. An issuer with no remaining component
// subject is deleted.
func (r *ImageRepositoryReconciler) revokeUnmatchedFederatedRobot(ctx context.Context, scopes federationScopes, robot parsedFederatedRobot, componentIssuers, integrationGrants, configured map[string]struct{}, keepSharedRepositoryRobots bool, remaining []renderedOIDCSubject) error {
	if robot.scopeHash == scopes.imageScope {
		if keepSharedRepositoryRobots {
			return r.refreshObservedRepositoryRobot(ctx, robot, remaining)
		}
		if _, keep := componentIssuers[robot.issuerHash]; keep {
			return nil
		}
		return r.deleteQuayRobot(ctx, robot.shortName)
	}
	if applicationGrantWanted(robot, integrationGrants) {
		return nil
	}
	if _, liveApplication := scopes.namespaceApplicationScopes[robot.scopeHash]; liveApplication {
		if _, issuerConfigured := configured[robot.issuerHash]; !issuerConfigured {
			return r.deleteQuayRobot(ctx, robot.shortName)
		}
	}
	if _, otherPath := scopes.namespaceImageScopes[robot.scopeHash]; otherPath {
		return r.removeFederatedRepositoryPermission(ctx, scopes.imageName, robot.shortName)
	}
	// The scope hash was not computed for this namespace. Drop only this
	// repository's grant. Deleting the account can remove a robot that another
	// namespace still uses.
	return r.removeFederatedRepositoryPermission(ctx, scopes.imageName, robot.shortName)
}

// applicationGrantWanted reports whether this robot's application and issuer are
// still rendered together. An issuer rendered for a different application on the
// same path does not keep this application grant.
func applicationGrantWanted(robot parsedFederatedRobot, integrationGrants map[string]struct{}) bool {
	_, ok := integrationGrants[robot.scopeHash+"\n"+robot.issuerHash]
	return ok
}

// refreshObservedRepositoryRobot rewrites one shared repository robot from the
// component subjects that remain for its issuer. When none remain, the robot
// account is deleted so its repository role and token do not stay behind.
func (r *ImageRepositoryReconciler) refreshObservedRepositoryRobot(ctx context.Context, robot parsedFederatedRobot, remaining []renderedOIDCSubject) error {
	matched := []renderedOIDCSubject{}
	for _, subject := range remaining {
		if oidcIssuerHash(subject.Issuer) == robot.issuerHash {
			matched = append(matched, subject)
		}
	}
	if len(matched) == 0 {
		return r.deleteQuayRobot(ctx, robot.shortName)
	}
	entries, err := federationEntries(matched)
	if err != nil {
		return err
	}
	return r.QuayClient.ReplaceRobotFederation(r.QuayOrganization, robot.shortName, entries)
}

// removeFederatedRepositoryPermission drops this repository's grant and leaves the robot account.
func (r *ImageRepositoryReconciler) removeFederatedRepositoryPermission(ctx context.Context, imageName, robotName string) error {
	log := ctrllog.FromContext(ctx).WithName("FederatedRobotCleanup")
	err := r.QuayClient.RemovePermissionsForRepositoryFromAccount(r.QuayOrganization, imageName, robotName, true)
	if err != nil {
		log.Error(err, "failed to remove federated robot repository permission", "RobotAccountName", robotName)
	}
	return err
}

// federatedRepositoryGrants returns federated robots that hold a grant on the Quay path.
// User accounts, other organizations, and names that do not match the federated
// robot pattern are ignored. The organization robot list is not used: it returns
// long-lived robot tokens.
func (r *ImageRepositoryReconciler) federatedRepositoryGrants(imageName string) ([]parsedFederatedRobot, error) {
	permissions, err := r.QuayClient.ListPermissionsForRepository(r.QuayOrganization, imageName)
	if err != nil {
		return nil, err
	}
	return parsedFederatedRobots(r.QuayOrganization, permissions), nil
}

// parsedFederatedRobots keeps names that match the federated robot pattern, in name order.
func parsedFederatedRobots(organization string, accounts map[string]quay.UserAccount) []parsedFederatedRobot {
	robots := []parsedFederatedRobot{}
	seen := map[string]struct{}{}
	for name, account := range accounts {
		robot, ok := parseFederatedRobotName(organization, name, account.IsRobot)
		if !ok {
			continue
		}
		if _, already := seen[robot.shortName]; already {
			continue
		}
		seen[robot.shortName] = struct{}{}
		robots = append(robots, robot)
	}
	slices.SortFunc(robots, func(left, right parsedFederatedRobot) int {
		return strings.Compare(left.shortName, right.shortName)
	})
	return robots
}

// issuerHashes returns the name hashes for issuers that still have subjects.
func issuerHashes(byIssuer map[string][]renderedOIDCSubject) map[string]struct{} {
	hashes := map[string]struct{}{}
	for issuer, subjects := range byIssuer {
		if issuer == "" || len(subjects) == 0 {
			continue
		}
		hashes[oidcIssuerHash(issuer)] = struct{}{}
	}
	return hashes
}

// configuredIssuerHashes returns the name hashes of issuers in the identities file.
func configuredIssuerHashes(identities []OIDCIdentity) map[string]struct{} {
	hashes := map[string]struct{}{}
	for _, identity := range identities {
		if identity.Issuer == "" {
			continue
		}
		hashes[oidcIssuerHash(identity.Issuer)] = struct{}{}
	}
	return hashes
}

// integrationGrantKeys returns scope-hash and issuer-hash pairs that still have an
// integration subject. The current application's pairs come from plan, so an
// issuer rendered only for another application on the path does not keep this
// application's grant.
func (r *ImageRepositoryReconciler) integrationGrantKeys(scopes federationScopes, plan oidcIssuerPlan) (map[string]struct{}, error) {
	keys := map[string]struct{}{}
	add := func(application string, subjects []renderedOIDCSubject) {
		if application == "" {
			return
		}
		scopeHash := oidcScopeHash(applicationPullRobotScope(scopes.namespace, application))
		for _, subject := range subjects {
			if subject.Issuer == "" {
				continue
			}
			keys[scopeHash+"\n"+oidcIssuerHash(subject.Issuer)] = struct{}{}
		}
	}
	if plan.application != "" {
		subjects := []renderedOIDCSubject{}
		for _, list := range plan.integrationByIssuer {
			subjects = append(subjects, list...)
		}
		add(plan.application, subjects)
	}
	for _, application := range scopes.pathApplications {
		if application == plan.application {
			continue
		}
		_, integrationSubjects, _, err := renderOIDCSubjects(r.oidcIdentities(), scopes.namespace, "", application)
		if err != nil {
			return nil, err
		}
		add(application, integrationSubjects)
	}
	return keys, nil
}

// cleanupFederatedRobots removes federated grants for a repository that is being deleted.
// The repository itself is excluded from the live scope set. A shared Quay path rewrites
// a repository robot when a provisioned repository that is not being deleted still has a
// component subject for that issuer. Otherwise the repository robot is deleted.
// An application robot loses this repository's grant when that application no longer
// renders the issuer. The account is deleted only when the scope hash matches an
// application still present in this namespace and the issuer is no longer configured.
// A hash that does not match a live application or image path loses the grant only.
// Errors are returned so the finalizer stays until revocation succeeds.
func (r *ImageRepositoryReconciler) cleanupFederatedRobots(ctx context.Context, imageRepository *irv1alpha1.ImageRepository) error {
	imageName, _ := r.getQuayImageNameAndURL(imageRepository, r.IsOldGroup)
	scopes, err := r.federationScopes(ctx, imageRepository, imageName, true)
	if err != nil {
		return err
	}
	return r.revokeUnmatchedFederatedRobots(ctx, imageRepository, scopes, oidcIssuerPlan{}, true)
}

// recordOIDCStatus stores the issuers and application this reconcile applied.
// An empty applied list clears oidc-issuers. An empty appliedApp clears oidc-application.
func recordOIDCStatus(imageRepository *irv1alpha1.ImageRepository, applied []string, message, appliedApp string) {
	if len(applied) == 0 {
		imageRepository.Status.Credentials.OIDCIssuers = nil
	} else {
		imageRepository.Status.Credentials.OIDCIssuers = applied
	}
	imageRepository.Status.Credentials.OIDCMessage = message
	imageRepository.Status.Credentials.OIDCApplication = appliedApp
}

// ensureFederatedRobot makes one robot's federation document and repository role
// match subjects. Creation, the federation POST, and the permission PUT are skipped
// when the robot already matches. Federation is written before the repository grant.
func (r *ImageRepositoryReconciler) ensureFederatedRobot(ctx context.Context, shortName, imageName string, isWrite bool, subjects []renderedOIDCSubject) error {
	log := ctrllog.FromContext(ctx).WithValues("RobotAccountName", shortName, "LoginName", quayRobotLoginName(r.QuayOrganization, shortName))
	entries, err := federationEntries(subjects)
	if err != nil {
		return err
	}
	existingRobot, err := r.QuayClient.GetRobotAccount(r.QuayOrganization, shortName)
	if err != nil {
		log.Error(err, "failed to get federated robot account", l.Action, l.ActionView)
		return err
	}
	// Quay answers a federation read for a missing robot with 400, not an empty
	// document. Skip that read until the account exists.
	current := []quay.RobotFederationConfig{}
	if existingRobot != nil {
		current, err = r.QuayClient.GetRobotFederation(r.QuayOrganization, shortName)
		if err != nil {
			return err
		}
	}
	permissions, err := r.QuayClient.ListPermissionsForRepository(r.QuayOrganization, imageName)
	if err != nil {
		return err
	}
	federationOK := federationConfigsMatch(current, entries)
	permissionOK := repositoryPermissionMatches(permissions, r.QuayOrganization, shortName, isWrite)
	if existingRobot != nil && federationOK && permissionOK {
		return nil
	}

	// Bind the desired subjects before granting repository access so a removed
	// subject cannot inherit a new grant when the federation update fails.
	if !federationOK {
		if existingRobot == nil {
			created, err := r.createFederatedRobot(ctx, shortName)
			if err != nil {
				return err
			}
			existingRobot = created
		}
		if err := r.QuayClient.ReplaceRobotFederation(r.QuayOrganization, shortName, entries); err != nil {
			log.Error(err, "failed to set robot federation", l.Action, l.ActionUpdate, l.Audit, "true")
			return err
		}
	}
	if existingRobot == nil {
		if _, err := r.createFederatedRobot(ctx, shortName); err != nil {
			return err
		}
	}
	if !permissionOK {
		if err := r.QuayClient.AddPermissionsForRepositoryToAccount(r.QuayOrganization, imageName, shortName, true, isWrite); err != nil {
			log.Error(err, "failed to add permissions to federated robot account", l.Action, l.ActionUpdate, l.Audit, "true")
			return err
		}
	}
	return nil
}

// createFederatedRobot creates the Quay robot and rejects a nil create response.
func (r *ImageRepositoryReconciler) createFederatedRobot(ctx context.Context, shortName string) (*quay.RobotAccount, error) {
	log := ctrllog.FromContext(ctx).WithValues("RobotAccountName", shortName, "LoginName", quayRobotLoginName(r.QuayOrganization, shortName))
	robot, err := r.QuayClient.CreateRobotAccount(r.QuayOrganization, shortName)
	if err != nil {
		log.Error(err, "failed to create federated robot account", l.Action, l.ActionAdd, l.Audit, "true")
		return nil, err
	}
	if robot == nil {
		err := fmt.Errorf("unexpected response from Quay: federated robot account %s is nil", shortName)
		log.Error(err, "nil federated robot account")
		return nil, err
	}
	return robot, nil
}

// deleteQuayRobot deletes a robot account. A robot Quay already reports as gone is success.
func (r *ImageRepositoryReconciler) deleteQuayRobot(ctx context.Context, robotName string) error {
	log := ctrllog.FromContext(ctx)
	deleted, err := r.QuayClient.DeleteRobotAccount(r.QuayOrganization, robotName)
	if err != nil {
		log.Error(err, "failed to delete federated robot account", "RobotAccountName", robotName, l.Action, l.ActionDelete, l.Audit, "true")
		return err
	}
	if deleted {
		log.Info("Deleted federated robot account", "RobotAccountName", robotName, l.Action, l.ActionDelete)
	}
	return nil
}

// componentSubjectsForImage appends component subjects from other ImageRepositories
// in the namespace that resolve to the same Quay repository, in both API groups.
// A sibling is included only after it has been provisioned. Integration subjects
// are not copied. A nil client returns own unchanged.
func (r *ImageRepositoryReconciler) componentSubjectsForImage(ctx context.Context, imageRepository *irv1alpha1.ImageRepository, imageName string, identities []OIDCIdentity, own []renderedOIDCSubject) ([]renderedOIDCSubject, error) {
	merged := append([]renderedOIDCSubject(nil), own...)
	if r.Client == nil || len(identities) == 0 {
		return merged, nil
	}
	_, imageURL := r.getQuayImageNameAndURL(imageRepository, r.IsOldGroup)
	appendFrom := func(other *irv1alpha1.ImageRepository, isOldGroup bool) error {
		if other.Name == imageRepository.Name && other.Namespace == imageRepository.Namespace && isOldGroup == r.IsOldGroup {
			return nil
		}
		if !federatedSiblingReady(other, isOldGroup) {
			return nil
		}
		otherName, otherURL := r.getQuayImageNameAndURL(other, isOldGroup)
		if otherURL != imageURL && otherName != imageName {
			return nil
		}
		serviceAccount := ""
		if isComponentLinked(other, isOldGroup) {
			serviceAccount = getComponentSaName(componentNameFromImageRepository(other, isOldGroup))
		}
		application := other.Labels[ApplicationNameLabelName]
		componentSubjects, _, _, err := renderOIDCSubjects(identities, other.Namespace, serviceAccount, application)
		if err != nil {
			return err
		}
		merged = append(merged, componentSubjects...)
		return nil
	}

	list := &irv1alpha1.ImageRepositoryList{}
	if err := r.Client.List(ctx, list, &client.ListOptions{Namespace: imageRepository.Namespace}); err != nil {
		return nil, err
	}
	for i := range list.Items {
		if err := appendFrom(&list.Items[i], false); err != nil {
			return nil, err
		}
	}
	oldList := &imagerepositoryv1alpha1.ImageRepositoryList{}
	if err := r.Client.List(ctx, oldList, &client.ListOptions{Namespace: imageRepository.Namespace}); err != nil {
		return nil, err
	}
	for i := range oldList.Items {
		converted := convertAppstudioToKonflux(&oldList.Items[i])
		if converted == nil {
			continue
		}
		if err := appendFrom(converted, true); err != nil {
			return nil, err
		}
	}
	return merged, nil
}

// federatedSiblingReady reports whether other has finished provisioning and is not
// being deleted. A repository still waiting for its Component has no finalizer, so
// its build subject must not be added to the shared robot.
func federatedSiblingReady(other *irv1alpha1.ImageRepository, isOldGroup bool) bool {
	if !other.DeletionTimestamp.IsZero() {
		return false
	}
	if isOldGroup {
		return controllerutil.ContainsFinalizer(other, ImageRepositoryFinalizerOldModel)
	}
	return controllerutil.ContainsFinalizer(other, ImageRepositoryFinalizer)
}

// federationConfigsMatch reports whether the stored document has the same issuer,
// subject, and audience list as desired. A stored api_scopes list is not a match:
// registry push and pull federation does not grant Quay management API access.
// Extra stored entries do not match.
func federationConfigsMatch(current, desired []quay.RobotFederationConfig) bool {
	if len(current) != len(desired) {
		return false
	}
	currentByKey := map[string][]string{}
	for _, entry := range current {
		if len(entry.APIScopes) > 0 {
			return false
		}
		currentByKey[entry.Issuer+"\n"+entry.Subject] = entry.Audiences
	}
	for _, entry := range desired {
		audiences, ok := currentByKey[entry.Issuer+"\n"+entry.Subject]
		if !ok || !slices.Equal(audiences, entry.Audiences) {
			return false
		}
	}
	return true
}

// repositoryPermissionMatches reports whether the robot already has the requested
// role on the repository. Quay may key the account by login name or by short name.
func repositoryPermissionMatches(permissions map[string]quay.UserAccount, organization, shortName string, isWrite bool) bool {
	want := "read"
	if isWrite {
		want = "write"
	}
	login := quayRobotLoginName(organization, shortName)
	for _, key := range []string{login, shortName} {
		account, ok := permissions[key]
		if ok && account.Role == want {
			return true
		}
	}
	return false
}

// componentNameFromImageRepository returns the component label for the API group
// the repository was read from.
func componentNameFromImageRepository(imageRepository *irv1alpha1.ImageRepository, isOldGroup bool) string {
	if isOldGroup {
		return imageRepository.Labels[ComponentNameLabelNameOldModel]
	}
	return imageRepository.Labels[ComponentNameLabelName]
}

// renderOIDCSubjects renders component and integration subjects for one repository.
// A missing template key is skipped and recorded in the returned message.
// Any other template error is returned.
func renderOIDCSubjects(identities []OIDCIdentity, namespace, serviceAccount, application string) ([]renderedOIDCSubject, []renderedOIDCSubject, string, error) {
	var componentSubjects []renderedOIDCSubject
	var integrationSubjects []renderedOIDCSubject
	var messages []string
	for _, identity := range identities {
		if identity.SubjectTemplate != "" {
			data := map[string]string{"Namespace": namespace}
			if serviceAccount != "" {
				data["ServiceAccount"] = serviceAccount
			}
			subject, err := renderOIDCTemplate("subject", identity.SubjectTemplate, data)
			if err != nil {
				if isMissingTemplateKey(err) {
					messages = append(messages, fmt.Sprintf("skipped subject for issuer %s: %s", identity.Issuer, err.Error()))
				} else {
					return nil, nil, "", err
				}
			} else if subject != "" {
				componentSubjects = append(componentSubjects, renderedOIDCSubject{
					Issuer:    identity.Issuer,
					Subject:   subject,
					Audiences: append([]string(nil), identity.Audiences...),
				})
			}
		}
		if identity.IntegrationTestSubjectTemplate == "" {
			continue
		}
		data := map[string]string{"Namespace": namespace}
		if application != "" {
			data["Application"] = application
		}
		subject, err := renderOIDCTemplate("integrationTestSubject", identity.IntegrationTestSubjectTemplate, data)
		if err != nil {
			if isMissingTemplateKey(err) {
				messages = append(messages, fmt.Sprintf("skipped integration-test subject for issuer %s: %s", identity.Issuer, err.Error()))
				continue
			}
			return nil, nil, "", err
		}
		if application == "" {
			messages = append(messages, fmt.Sprintf("skipped integration-test subject for issuer %s: ImageRepository has no %s label", identity.Issuer, ApplicationNameLabelName))
			continue
		}
		integrationSubjects = append(integrationSubjects, renderedOIDCSubject{
			Issuer:    identity.Issuer,
			Subject:   subject,
			Audiences: append([]string(nil), identity.Audiences...),
		})
	}
	slices.Sort(messages)
	return componentSubjects, integrationSubjects, strings.Join(messages, "; "), nil
}

// renderOIDCTemplate executes a template with missingkey=error.
func renderOIDCTemplate(name, text string, data map[string]string) (string, error) {
	tmpl, err := template.New(name).Option("missingkey=error").Parse(text)
	if err != nil {
		return "", fmt.Errorf("parse %s template: %w", name, err)
	}
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// isMissingTemplateKey reports the text/template error for a data key that was not set.
func isMissingTemplateKey(err error) bool {
	return err != nil && strings.Contains(err.Error(), "map has no entry for key")
}

// groupOIDCSubjects groups rendered subjects by issuer and keeps their order.
func groupOIDCSubjects(subjects []renderedOIDCSubject) map[string][]renderedOIDCSubject {
	grouped := map[string][]renderedOIDCSubject{}
	for _, subject := range subjects {
		grouped[subject.Issuer] = append(grouped[subject.Issuer], subject)
	}
	return grouped
}

// federationEntries converts subjects into the Quay federation document.
// Entries are sorted by issuer and subject. The same issuer and subject with
// different audiences is an error. Identical duplicates are collapsed.
func federationEntries(subjects []renderedOIDCSubject) ([]quay.RobotFederationConfig, error) {
	sorted := append([]renderedOIDCSubject(nil), subjects...)
	slices.SortFunc(sorted, func(a, b renderedOIDCSubject) int {
		if a.Issuer != b.Issuer {
			return strings.Compare(a.Issuer, b.Issuer)
		}
		return strings.Compare(a.Subject, b.Subject)
	})
	entries := make([]quay.RobotFederationConfig, 0, len(sorted))
	seen := map[string][]string{}
	for _, subject := range sorted {
		key := subject.Issuer + "\n" + subject.Subject
		if previous, ok := seen[key]; ok {
			if !slices.Equal(previous, subject.Audiences) {
				return nil, fmt.Errorf("issuer %s subject %s has conflicting audiences", subject.Issuer, subject.Subject)
			}
			continue
		}
		seen[key] = append([]string(nil), subject.Audiences...)
		entries = append(entries, quay.RobotFederationConfig{
			Issuer:    subject.Issuer,
			Subject:   subject.Subject,
			Audiences: append([]string(nil), subject.Audiences...),
		})
	}
	return entries, nil
}

// sortedKeys returns the keys of set in lexicographic order so Quay writes are stable.
func sortedKeys(set map[string]struct{}) []string {
	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}
