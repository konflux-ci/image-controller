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
	mu                           sync.RWMutex
	identities                   []OIDCIdentity
	disableLongLivedRobotSecrets bool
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

// SetDisableLongLivedRobotSecrets controls dockerconfigjson writes and service account linking.
func (s *OIDCSettings) SetDisableLongLivedRobotSecrets(disable bool) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.disableLongLivedRobotSecrets = disable
	s.mu.Unlock()
}

// DisableLongLivedRobotSecrets reports whether dockerconfigjson writes are skipped.
func (s *OIDCSettings) DisableLongLivedRobotSecrets() bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.disableLongLivedRobotSecrets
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
	issuerSum := sha256.Sum256([]byte(issuer))
	scopeSum := sha256.Sum256([]byte(scope))
	name := "k" + hex.EncodeToString(issuerSum[:5]) + "_" + hex.EncodeToString(scopeSum[:10])
	if isPull {
		name += "_pull"
	}
	return name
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

// longLivedRobotSecretsDisabled reports whether per-repository dockerconfig secrets
// are skipped. A nil OIDC settings pointer leaves those secrets enabled.
func (r *ImageRepositoryReconciler) longLivedRobotSecretsDisabled() bool {
	return r.OIDC != nil && r.OIDC.DisableLongLivedRobotSecrets()
}

// reconcileOIDCFederation ensures one push robot and one pull robot per issuer for
// the repository, plus one application pull robot per issuer for the integration-test
// subject. Legacy random-suffix robots and the namespace pull robot are not federated.
//
// No configured identities and no previously applied issuers means no Quay calls.
// No configured identities with previously applied issuers deletes those robots
// through the robot API and does not call the federation endpoint.
func (r *ImageRepositoryReconciler) reconcileOIDCFederation(ctx context.Context, imageRepository *irv1alpha1.ImageRepository) error {
	identities := r.oidcIdentities()
	previous := append([]string(nil), imageRepository.Status.Credentials.OIDCIssuers...)
	previousApp := imageRepository.Status.Credentials.OIDCApplication
	if len(identities) == 0 && len(previous) == 0 && previousApp == "" {
		return nil
	}

	imageName, _ := r.getQuayImageNameAndURL(imageRepository, r.IsOldGroup)
	application := imageRepository.Labels[ApplicationNameLabelName]
	if len(identities) == 0 {
		return r.clearRecordedFederation(ctx, imageRepository, imageName, application, previous, previousApp)
	}

	plan, err := r.desiredOIDCFederation(ctx, imageRepository, imageName, application, previous, previousApp, identities)
	if err != nil {
		return err
	}
	applied, appliedApp, err := r.applyOIDCFederation(ctx, imageRepository, plan)
	if err != nil {
		return err
	}
	if err := r.revokePreviousApplication(ctx, imageRepository, plan); err != nil {
		return err
	}
	if err := r.deleteRemovedIssuers(ctx, imageRepository, plan, applied); err != nil {
		return err
	}
	recordOIDCStatus(imageRepository, applied, plan.message, appliedApp)
	return nil
}

// oidcIssuerPlan is the federation this reconcile wants for one ImageRepository.
// It is computed once. Later steps apply it, revoke the previous application,
// and delete issuers that disappeared. They do not render templates or list
// sibling repositories again.
type oidcIssuerPlan struct {
	// imageName is the Quay repository path, such as tenant/component.
	// Push and pull robot names are a hash of this path and the issuer, and
	// permission calls use the same path. The ImageRepository object name is not the path.
	imageName string
	// application is the current appstudio.redhat.com/application label.
	// It names the application pull robot. An empty label means this reconcile
	// has no application scope. deleteRemovedIssuers also uses it so a removed
	// issuer deletes that application robot.
	application string
	// previous is status.credentials.oidc-issuers from before this reconcile.
	// Issuers that were applied and now have no subjects must still be visited,
	// or their robots would be left in place. revokePreviousApplication walks
	// this list, and deleteRemovedIssuers compares it with the issuers that were kept.
	previous []string
	// previousApp is status.credentials.oidc-application from before this reconcile.
	// The application label can change, and this is the scope to revoke. Issuer
	// deletion also uses it so the robot for the old application is deleted along
	// with the current one.
	previousApp string
	// message is skipped-template text from rendering, such as a missing component
	// service account. It is written to status.credentials.oidc-message and does
	// not affect Quay calls.
	message string
	// componentByIssuer holds build subjects grouped by issuer, including subjects
	// from other ImageRepositories on the same Quay URL. A non-empty list is the
	// push and pull federation for that issuer. An empty list for an issuer in
	// previous means those two repository robots are deleted. Merging siblings
	// stops one repository from replacing the other's build identity.
	componentByIssuer map[string][]renderedOIDCSubject
	// integrationByIssuer holds integration-test subjects for this repository's
	// application only. A non-empty list together with application is the read-only
	// federation for the application pull robot. The application robot is shared
	// by the application label, not by the Quay URL.
	integrationByIssuer map[string][]renderedOIDCSubject
	// issuers is the sorted union of component issuers, integration issuers, and
	// previous. The apply loop walks this once. A previous issuer with no subjects
	// is still included, so its robots are deleted. Sorting keeps the Quay call
	// order stable across reconciles.
	issuers []string
}

// clearRecordedFederation deletes robots recorded for a repository whose identities
// configuration is now empty, then clears the OIDC status fields.
func (r *ImageRepositoryReconciler) clearRecordedFederation(ctx context.Context, imageRepository *irv1alpha1.ImageRepository, imageName, application string, previous []string, previousApp string) error {
	if err := r.deleteIssuersForApplications(ctx, imageRepository, imageName, application, previousApp, previous); err != nil {
		return err
	}
	imageRepository.Status.Credentials.OIDCIssuers = nil
	imageRepository.Status.Credentials.OIDCMessage = ""
	imageRepository.Status.Credentials.OIDCApplication = ""
	return nil
}

// desiredOIDCFederation renders component and integration subjects. Component
// subjects from other ImageRepositories on the same Quay URL are included.
func (r *ImageRepositoryReconciler) desiredOIDCFederation(ctx context.Context, imageRepository *irv1alpha1.ImageRepository, imageName, application string, previous []string, previousApp string, identities []OIDCIdentity) (oidcIssuerPlan, error) {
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
	for _, issuer := range previous {
		if issuer != "" {
			issuerSet[issuer] = struct{}{}
		}
	}
	return oidcIssuerPlan{
		imageName:           imageName,
		application:         application,
		previous:            previous,
		previousApp:         previousApp,
		message:             message,
		componentByIssuer:   componentByIssuer,
		integrationByIssuer: integrationByIssuer,
		issuers:             sortedKeys(issuerSet),
	}, nil
}

// applyOIDCFederation ensures robots for issuers that still have subjects and
// deletes repository robots whose component subjects are gone. Issuers that
// disappeared entirely are removed later by deleteRemovedIssuers.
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
	} else if slices.Contains(plan.previous, issuer) {
		if err := r.deleteQuayRobot(ctx, federatedRobotShortName(plan.imageName, issuer, false)); err != nil {
			return false, false, err
		}
		if err := r.deleteQuayRobot(ctx, federatedRobotShortName(plan.imageName, issuer, true)); err != nil {
			return false, false, err
		}
	}

	integrationSubjects := plan.integrationByIssuer[issuer]
	if len(integrationSubjects) > 0 && plan.application != "" {
		appRobot := federatedRobotShortName(applicationPullRobotScope(imageRepository.Namespace, plan.application), issuer, true)
		if err := r.ensureFederatedRobot(ctx, appRobot, plan.imageName, false, integrationSubjects); err != nil {
			return false, false, err
		}
		return true, true, nil
	}
	if plan.previousApp != "" && slices.Contains(plan.previous, issuer) {
		if err := r.revokeApplicationPullRobot(ctx, imageRepository, plan.imageName, plan.previousApp, issuer); err != nil {
			return false, false, err
		}
	}
	return kept, false, nil
}

// revokePreviousApplication removes the application pull scope recorded before a
// label change. The current label is applied by applyOIDCFederation.
func (r *ImageRepositoryReconciler) revokePreviousApplication(ctx context.Context, imageRepository *irv1alpha1.ImageRepository, plan oidcIssuerPlan) error {
	if plan.previousApp == "" || plan.previousApp == plan.application {
		return nil
	}
	for _, issuer := range plan.previous {
		if err := r.revokeApplicationPullRobot(ctx, imageRepository, plan.imageName, plan.previousApp, issuer); err != nil {
			return err
		}
	}
	return nil
}

// deleteRemovedIssuers deletes robots for issuers that were applied and are not
// anymore. Removing an issuer deletes its application robot even when other
// repositories in the application still exist.
func (r *ImageRepositoryReconciler) deleteRemovedIssuers(ctx context.Context, imageRepository *irv1alpha1.ImageRepository, plan oidcIssuerPlan, applied []string) error {
	appliedSet := map[string]struct{}{}
	for _, issuer := range applied {
		appliedSet[issuer] = struct{}{}
	}
	removed := make([]string, 0)
	for _, issuer := range plan.previous {
		_, stillApplied := appliedSet[issuer]
		if !stillApplied && issuer != "" {
			removed = append(removed, issuer)
		}
	}
	return r.deleteIssuersForApplications(ctx, imageRepository, plan.imageName, plan.application, plan.previousApp, removed)
}

// deleteIssuersForApplications deletes the given issuers' robots for the current
// application label and the previously recorded application. With no application
// at all, it still deletes the repository push and pull robots.
func (r *ImageRepositoryReconciler) deleteIssuersForApplications(ctx context.Context, imageRepository *irv1alpha1.ImageRepository, imageName, application, previousApp string, issuers []string) error {
	apps := uniqueNonEmpty(application, previousApp)
	for _, app := range apps {
		if err := r.deleteIssuersRobots(ctx, imageRepository, imageName, app, issuers); err != nil {
			return err
		}
	}
	if len(apps) == 0 {
		if err := r.deleteIssuersRobots(ctx, imageRepository, imageName, "", issuers); err != nil {
			return err
		}
	}
	return nil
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
	current, err := r.QuayClient.GetRobotFederation(r.QuayOrganization, shortName)
	if err != nil {
		return err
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

// deleteIssuersRobots deletes the per-repository push and pull robots for each
// issuer, and the application pull robot for that issuer. Issuer removal is
// cluster-wide, so the application robot is deleted even when other repositories
// in the application still exist. Those repositories delete the same robot.
func (r *ImageRepositoryReconciler) deleteIssuersRobots(ctx context.Context, imageRepository *irv1alpha1.ImageRepository, imageName, application string, issuers []string) error {
	seen := map[string]struct{}{}
	for _, issuer := range issuers {
		if issuer == "" {
			continue
		}
		if _, ok := seen[issuer]; ok {
			continue
		}
		seen[issuer] = struct{}{}
		if err := r.deleteQuayRobot(ctx, federatedRobotShortName(imageName, issuer, false)); err != nil {
			return err
		}
		if err := r.deleteQuayRobot(ctx, federatedRobotShortName(imageName, issuer, true)); err != nil {
			return err
		}
		if application != "" {
			appRobot := federatedRobotShortName(applicationPullRobotScope(imageRepository.Namespace, application), issuer, true)
			if err := r.deleteQuayRobot(ctx, appRobot); err != nil {
				return err
			}
		}
	}
	return nil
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

// cleanupFederatedRobots deletes federated robots recorded on the ImageRepository.
// Per-repository robots are kept when another ImageRepository uses the same Quay
// repository; their federation list is rewritten from the remaining repositories.
// The application pull robot is deleted only when this is the last ImageRepository
// for that application. Otherwise only this repository's read grant is removed.
// Errors are returned so the finalizer stays until revocation succeeds.
func (r *ImageRepositoryReconciler) cleanupFederatedRobots(ctx context.Context, imageRepository *irv1alpha1.ImageRepository) error {
	issuers := imageRepository.Status.Credentials.OIDCIssuers
	if len(issuers) == 0 {
		return nil
	}
	scope, err := r.federationCleanupScope(ctx, imageRepository)
	if err != nil {
		return err
	}

	// Keep going after an issuer fails so one Quay error does not skip the rest.
	// The finalizer stays until the last error is cleared on a later retry.
	var cleanupErr error
	for _, issuer := range issuers {
		if issuer == "" {
			continue
		}
		if err := r.cleanupIssuerRobots(ctx, imageRepository, scope, issuer); err != nil {
			cleanupErr = err
		}
	}
	return cleanupErr
}

// federationCleanupScope is the deletion context shared by every issuer on one ImageRepository.
type federationCleanupScope struct {
	imageName                  string
	application                string
	sharedRepository           bool
	otherApplicationRepository bool
}

// federationCleanupScope resolves whether the Quay URL and the application are
// shared with another ImageRepository. The application is the label, or
// status.oidc-application when the label is already gone. A list error is
// returned so cleanup does not guess.
func (r *ImageRepositoryReconciler) federationCleanupScope(ctx context.Context, imageRepository *irv1alpha1.ImageRepository) (federationCleanupScope, error) {
	log := ctrllog.FromContext(ctx).WithName("FederatedRobotCleanup")
	imageName, imageURL := r.getQuayImageNameAndURL(imageRepository, r.IsOldGroup)
	sharedRepository, err := r.ImageRepositoryForSameUrlExists(ctx, imageRepository, imageURL)
	if err != nil {
		log.Error(err, "failed to check for another image repository")
		return federationCleanupScope{}, err
	}
	application := imageRepository.Labels[ApplicationNameLabelName]
	if application == "" {
		application = imageRepository.Status.Credentials.OIDCApplication
	}
	otherApplicationRepository := false
	if application != "" {
		otherApplicationRepository, err = r.otherImageRepositoryForApplication(ctx, imageRepository, application)
		if err != nil {
			log.Error(err, "failed to check for another application image repository")
			return federationCleanupScope{}, err
		}
	}
	return federationCleanupScope{
		imageName:                  imageName,
		application:                application,
		sharedRepository:           sharedRepository,
		otherApplicationRepository: otherApplicationRepository,
	}, nil
}

// cleanupIssuerRobots refreshes or deletes this repository's robots, then deletes
// or unlinks the application pull robot. Both steps run so the returned error is
// the later failure when both fail.
func (r *ImageRepositoryReconciler) cleanupIssuerRobots(ctx context.Context, imageRepository *irv1alpha1.ImageRepository, scope federationCleanupScope, issuer string) error {
	var cleanupErr error
	if err := r.cleanupRepositoryRobots(ctx, imageRepository, scope, issuer); err != nil {
		cleanupErr = err
	}
	if err := r.cleanupApplicationPullRobot(ctx, imageRepository, scope, issuer); err != nil {
		cleanupErr = err
	}
	return cleanupErr
}

// cleanupRepositoryRobots rewrites federation from the remaining repositories when
// the Quay URL is shared, and deletes the push and pull robots otherwise.
func (r *ImageRepositoryReconciler) cleanupRepositoryRobots(ctx context.Context, imageRepository *irv1alpha1.ImageRepository, scope federationCleanupScope, issuer string) error {
	if scope.sharedRepository {
		log := ctrllog.FromContext(ctx).WithName("FederatedRobotCleanup")
		err := r.refreshSharedRepositoryFederation(ctx, imageRepository, scope.imageName, issuer)
		if err != nil {
			log.Error(err, "failed to refresh shared repository federation", l.Action, l.ActionUpdate, l.Audit, "true")
		}
		return err
	}
	var cleanupErr error
	if err := r.deleteQuayRobot(ctx, federatedRobotShortName(scope.imageName, issuer, false)); err != nil {
		cleanupErr = err
	}
	if err := r.deleteQuayRobot(ctx, federatedRobotShortName(scope.imageName, issuer, true)); err != nil {
		cleanupErr = err
	}
	return cleanupErr
}

// cleanupApplicationPullRobot deletes the application robot when this is the last
// repository for the application. A shared Quay URL keeps the grant. Otherwise
// only this repository's read permission is removed.
func (r *ImageRepositoryReconciler) cleanupApplicationPullRobot(ctx context.Context, imageRepository *irv1alpha1.ImageRepository, scope federationCleanupScope, issuer string) error {
	if scope.application == "" {
		return nil
	}
	appRobot := federatedRobotShortName(applicationPullRobotScope(imageRepository.Namespace, scope.application), issuer, true)
	if !scope.otherApplicationRepository {
		return r.deleteQuayRobot(ctx, appRobot)
	}
	if scope.sharedRepository {
		return nil
	}
	log := ctrllog.FromContext(ctx).WithName("FederatedRobotCleanup")
	err := r.QuayClient.RemovePermissionsForRepositoryFromAccount(r.QuayOrganization, scope.imageName, appRobot, true)
	if err != nil {
		log.Error(err, "failed to remove application pull robot repository permission", "RobotAccountName", appRobot)
	}
	return err
}

// refreshSharedRepositoryFederation replaces the push and pull federation documents
// for one issuer with the component subjects of the ImageRepositories that still
// use this Quay URL. The repository being deleted contributes no subjects.
func (r *ImageRepositoryReconciler) refreshSharedRepositoryFederation(ctx context.Context, imageRepository *irv1alpha1.ImageRepository, imageName, issuer string) error {
	subjects, err := r.componentSubjectsForImage(ctx, imageRepository, imageName, r.oidcIdentities(), nil)
	if err != nil {
		return err
	}
	var issuerSubjects []renderedOIDCSubject
	for _, subject := range subjects {
		if subject.Issuer == issuer {
			issuerSubjects = append(issuerSubjects, subject)
		}
	}
	entries, err := federationEntries(issuerSubjects)
	if err != nil {
		return err
	}
	if err := r.QuayClient.ReplaceRobotFederation(r.QuayOrganization, federatedRobotShortName(imageName, issuer, false), entries); err != nil {
		return err
	}
	return r.QuayClient.ReplaceRobotFederation(r.QuayOrganization, federatedRobotShortName(imageName, issuer, true), entries)
}

// revokeApplicationPullRobot deletes the application robot when no other repository
// in the application remains, and otherwise removes only this repository's permission.
// A nil client is a no-op.
func (r *ImageRepositoryReconciler) revokeApplicationPullRobot(ctx context.Context, imageRepository *irv1alpha1.ImageRepository, imageName, application, issuer string) error {
	if application == "" || issuer == "" || r.Client == nil {
		return nil
	}
	appRobot := federatedRobotShortName(applicationPullRobotScope(imageRepository.Namespace, application), issuer, true)
	other, err := r.otherImageRepositoryForApplication(ctx, imageRepository, application)
	if err != nil {
		return err
	}
	if !other {
		return r.deleteQuayRobot(ctx, appRobot)
	}
	return r.QuayClient.RemovePermissionsForRepositoryFromAccount(r.QuayOrganization, imageName, appRobot, true)
}

// componentSubjectsForImage appends component subjects from other ImageRepositories
// in the namespace that resolve to the same Quay repository, in both API groups.
// Integration subjects are not copied. A nil client returns own unchanged.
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

// federationConfigsMatch reports whether the stored document has the same issuer,
// subject, and audience list as desired. Extra stored entries do not match.
func federationConfigsMatch(current, desired []quay.RobotFederationConfig) bool {
	if len(current) != len(desired) {
		return false
	}
	currentByKey := map[string][]string{}
	for _, entry := range current {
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

// uniqueNonEmpty returns values in order, dropping empty strings and duplicates.
func uniqueNonEmpty(values ...string) []string {
	seen := map[string]struct{}{}
	var out []string
	for _, value := range values {
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	return out
}

// otherImageRepositoryForApplication reports whether another ImageRepository in the
// namespace, in either API group, carries the application label. This repository is skipped.
func (r *ImageRepositoryReconciler) otherImageRepositoryForApplication(ctx context.Context, imageRepository *irv1alpha1.ImageRepository, application string) (bool, error) {
	list := &irv1alpha1.ImageRepositoryList{}
	if err := r.Client.List(ctx, list, &client.ListOptions{Namespace: imageRepository.Namespace}); err != nil {
		return false, err
	}
	for i := range list.Items {
		other := &list.Items[i]
		if other.Name == imageRepository.Name && !r.IsOldGroup {
			continue
		}
		if other.Labels[ApplicationNameLabelName] == application {
			return true, nil
		}
	}

	// remove after fully migrated to new group - start
	oldList := &imagerepositoryv1alpha1.ImageRepositoryList{}
	if err := r.Client.List(ctx, oldList, &client.ListOptions{Namespace: imageRepository.Namespace}); err != nil {
		return false, err
	}
	for i := range oldList.Items {
		other := &oldList.Items[i]
		if other.Name == imageRepository.Name && r.IsOldGroup {
			continue
		}
		if other.Labels[ApplicationNameLabelName] == application {
			return true, nil
		}
	}
	// remove after fully migrated to new group - end
	return false, nil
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
