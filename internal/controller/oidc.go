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
	"errors"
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
// An empty path, a missing file, or an empty file yields no identities and no error.
// The controller then makes no federation HTTP calls. Issuers previously recorded
// on ImageRepository status are removed with the robot delete API, because that
// trust is no longer configured.
func LoadOIDCIdentities(path string) ([]OIDCIdentity, error) {
	if path == "" {
		return nil, nil
	}
	// The path is the operator flag, not request input.
	// #nosec G304 -- operator config path from --oidc-identities-file, not request input
	data, err := os.ReadFile(path) //nolint:gosec
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read oidc identities file: %w", err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, nil
	}
	var file oidcIdentitiesFile
	if err := yaml.Unmarshal(data, &file); err != nil {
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
	return file.Identities, nil
}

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
	for _, audience := range identity.Audiences {
		if audience == "" {
			return fmt.Errorf("identities[%d]: audience must be a non-empty string", index)
		}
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

type renderedOIDCSubject struct {
	Issuer    string
	Subject   string
	Audiences []string
}

func (r *ImageRepositoryReconciler) oidcIdentities() []OIDCIdentity {
	if r.OIDC == nil {
		return nil
	}
	return r.OIDC.Identities()
}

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
	if len(identities) == 0 && len(previous) == 0 {
		return nil
	}

	imageName, _ := r.getQuayImageNameAndURL(imageRepository, r.IsOldGroup)
	application := imageRepository.Labels[ApplicationNameLabelName]
	serviceAccount := ""
	if isComponentLinked(imageRepository, r.IsOldGroup) {
		serviceAccount = getComponentSaName(componentNameFromImageRepository(imageRepository, r.IsOldGroup))
	}

	if len(identities) == 0 {
		if err := r.deleteIssuersRobots(ctx, imageRepository, imageName, application, previous); err != nil {
			return err
		}
		imageRepository.Status.Credentials.OIDCIssuers = nil
		imageRepository.Status.Credentials.OIDCMessage = ""
		return nil
	}

	componentSubjects, integrationSubjects, message, err := renderOIDCSubjects(identities, imageRepository.Namespace, serviceAccount, application)
	if err != nil {
		return err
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
	applied := make([]string, 0, len(issuerSet))
	for _, issuer := range sortedKeys(issuerSet) {
		kept := false
		if subjects := componentByIssuer[issuer]; len(subjects) > 0 {
			pushName := federatedRobotShortName(imageName, issuer, false)
			pullName := federatedRobotShortName(imageName, issuer, true)
			if err := r.ensureFederatedRobot(ctx, pushName, imageName, true, subjects); err != nil {
				return err
			}
			if err := r.ensureFederatedRobot(ctx, pullName, imageName, false, subjects); err != nil {
				return err
			}
			kept = true
		}
		if subjects := integrationByIssuer[issuer]; len(subjects) > 0 && application != "" {
			appRobot := federatedRobotShortName(applicationPullRobotScope(imageRepository.Namespace, application), issuer, true)
			if err := r.ensureFederatedRobot(ctx, appRobot, imageName, false, subjects); err != nil {
				return err
			}
			kept = true
		}
		if kept {
			applied = append(applied, issuer)
		}
	}

	removed := make([]string, 0)
	appliedSet := map[string]struct{}{}
	for _, issuer := range applied {
		appliedSet[issuer] = struct{}{}
	}
	for _, issuer := range previous {
		if _, ok := appliedSet[issuer]; !ok && issuer != "" {
			removed = append(removed, issuer)
		}
	}
	if err := r.deleteIssuersRobots(ctx, imageRepository, imageName, application, removed); err != nil {
		return err
	}

	if len(applied) == 0 {
		imageRepository.Status.Credentials.OIDCIssuers = nil
	} else {
		imageRepository.Status.Credentials.OIDCIssuers = applied
	}
	imageRepository.Status.Credentials.OIDCMessage = message
	return nil
}

func (r *ImageRepositoryReconciler) ensureFederatedRobot(ctx context.Context, shortName, imageName string, isWrite bool, subjects []renderedOIDCSubject) error {
	log := ctrllog.FromContext(ctx).WithValues("RobotAccountName", shortName, "LoginName", quayRobotLoginName(r.QuayOrganization, shortName))
	robot, err := r.QuayClient.CreateRobotAccount(r.QuayOrganization, shortName)
	if err != nil {
		log.Error(err, "failed to create federated robot account", l.Action, l.ActionAdd, l.Audit, "true")
		return err
	}
	if robot == nil {
		err := fmt.Errorf("unexpected response from Quay: federated robot account %s is nil", shortName)
		log.Error(err, "nil federated robot account")
		return err
	}
	// CreateRobotAccount already adopts an existing robot. Reconcile then overwrites
	// permissions and federation to the desired state. The permission client turns
	// the short name into the login name {org}+{shortName}.
	if err := r.QuayClient.AddPermissionsForRepositoryToAccount(r.QuayOrganization, imageName, shortName, true, isWrite); err != nil {
		log.Error(err, "failed to add permissions to federated robot account", l.Action, l.ActionUpdate, l.Audit, "true")
		return err
	}
	entries, err := federationEntries(subjects)
	if err != nil {
		return err
	}
	if err := r.QuayClient.ReplaceRobotFederation(r.QuayOrganization, shortName, entries); err != nil {
		log.Error(err, "failed to set robot federation", l.Action, l.ActionUpdate, l.Audit, "true")
		return err
	}
	return nil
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
// repository. The application pull robot is deleted only when this is the last
// ImageRepository for that application. Otherwise only this repository's read
// grant is removed. Errors are logged and do not block finalizer removal.
func (r *ImageRepositoryReconciler) cleanupFederatedRobots(ctx context.Context, imageRepository *irv1alpha1.ImageRepository) {
	log := ctrllog.FromContext(ctx).WithName("FederatedRobotCleanup")
	issuers := imageRepository.Status.Credentials.OIDCIssuers
	if len(issuers) == 0 {
		return
	}
	imageName, imageURL := r.getQuayImageNameAndURL(imageRepository, r.IsOldGroup)
	sharedRepository, err := r.ImageRepositoryForSameUrlExists(ctx, imageRepository, imageURL)
	if err != nil {
		log.Error(err, "failed to check for another image repository; leaving federated robots in place")
		return
	}
	application := imageRepository.Labels[ApplicationNameLabelName]
	otherApplicationRepository := false
	if application != "" {
		otherApplicationRepository, err = r.otherImageRepositoryForApplication(ctx, imageRepository, application)
		if err != nil {
			log.Error(err, "failed to check for another application image repository; leaving federated robots in place")
			return
		}
	}

	for _, issuer := range issuers {
		if issuer == "" {
			continue
		}
		if !sharedRepository {
			if _, err := r.QuayClient.DeleteRobotAccount(r.QuayOrganization, federatedRobotShortName(imageName, issuer, false)); err != nil {
				log.Error(err, "failed to delete federated push robot account", l.Action, l.ActionDelete, l.Audit, "true")
			}
			if _, err := r.QuayClient.DeleteRobotAccount(r.QuayOrganization, federatedRobotShortName(imageName, issuer, true)); err != nil {
				log.Error(err, "failed to delete federated pull robot account", l.Action, l.ActionDelete, l.Audit, "true")
			}
		}
		if application == "" {
			continue
		}
		appRobot := federatedRobotShortName(applicationPullRobotScope(imageRepository.Namespace, application), issuer, true)
		if !otherApplicationRepository {
			if _, err := r.QuayClient.DeleteRobotAccount(r.QuayOrganization, appRobot); err != nil {
				log.Error(err, "failed to delete application pull robot account", l.Action, l.ActionDelete, l.Audit, "true")
			}
			continue
		}
		if sharedRepository {
			continue
		}
		if err := r.QuayClient.RemovePermissionsForRepositoryFromAccount(r.QuayOrganization, imageName, appRobot, true); err != nil {
			log.Error(err, "failed to remove application pull robot repository permission", "RobotAccountName", appRobot)
		}
	}
}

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

func componentNameFromImageRepository(imageRepository *irv1alpha1.ImageRepository, isOldGroup bool) string {
	if isOldGroup {
		return imageRepository.Labels[ComponentNameLabelNameOldModel]
	}
	return imageRepository.Labels[ComponentNameLabelName]
}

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

func isMissingTemplateKey(err error) bool {
	return err != nil && strings.Contains(err.Error(), "map has no entry for key")
}

func groupOIDCSubjects(subjects []renderedOIDCSubject) map[string][]renderedOIDCSubject {
	grouped := map[string][]renderedOIDCSubject{}
	for _, subject := range subjects {
		grouped[subject.Issuer] = append(grouped[subject.Issuer], subject)
	}
	return grouped
}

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

func sortedKeys(set map[string]struct{}) []string {
	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}
