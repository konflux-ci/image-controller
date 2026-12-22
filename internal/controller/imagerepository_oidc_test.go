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
	"fmt"
	"sync"

	"github.com/konflux-ci/image-controller/pkg/quay"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	k8sErrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"

	irv1alpha1 "github.com/konflux-ci/image-controller/api/konflux/v1alpha1"
)

const oidcFederationNamespace = "oidc-federation"

const (
	oidcIssuerA = "https://oidc.hub-a.example.com"
	oidcIssuerB = "https://oidc.hub-b.example.com"
)

var _ = Describe("Image repository OIDC federation", func() {
	var (
		spy           *oidcQuaySpy
		repoKeys      []types.NamespacedName
		componentKeys []types.NamespacedName
		saKeys        []types.NamespacedName
	)

	BeforeEach(func() {
		createNamespace(oidcFederationNamespace)
		createNamespace(kubeSystemNamespace)
		testOIDCSettings.SetIdentities(nil)
		testOIDCSettings.SetDisableLongLivedRobotSecrets(false)
		spy = newOIDCQuaySpy()
		spy.install()
		repoKeys = nil
		componentKeys = nil
		saKeys = nil
	})

	AfterEach(func() {
		for _, key := range repoKeys {
			deleteImageRepository(key)
		}
		for _, key := range componentKeys {
			deleteComponent(key)
		}
		for _, key := range saKeys {
			deleteServiceAccount(key)
		}
		namespaceSecret := &corev1.Secret{}
		namespaceSecret.Name = namespacePullSecretName
		namespaceSecret.Namespace = oidcFederationNamespace
		err := k8sClient.Delete(ctx, namespaceSecret)
		if err != nil && !k8sErrors.IsNotFound(err) {
			Fail(err.Error())
		}
		testOIDCSettings.SetIdentities(nil)
		testOIDCSettings.SetDisableLongLivedRobotSecrets(false)
		quay.ResetTestQuayClient()
	})

	It("keeps long-lived secrets and federates per-repository robots when the flag is off", func() {
		testOIDCSettings.SetIdentities(oidcTwoIssuerIdentities())
		repoKey, componentName, saName := createFederatedImageRepository("oidc-off", &repoKeys, &componentKeys, &saKeys)

		Eventually(func() irv1alpha1.ImageRepositoryState {
			return getImageRepository(repoKey).Status.State
		}, timeout, interval).Should(Equal(irv1alpha1.ImageRepositoryStateReady))

		imageRepository := getImageRepository(repoKey)
		Expect(imageRepository.Status.Credentials.OIDCIssuers).To(Equal([]string{oidcIssuerA, oidcIssuerB}))

		repoPath := oidcFederationNamespace + "/" + componentName
		pushA := federatedRobotShortName(repoPath, oidcIssuerA, false)
		pullA := federatedRobotShortName(repoPath, oidcIssuerA, true)
		pushB := federatedRobotShortName(repoPath, oidcIssuerB, false)
		pullB := federatedRobotShortName(repoPath, oidcIssuerB, true)
		appA := federatedRobotShortName(applicationPullRobotScope(oidcFederationNamespace, defaultComponentApplication), oidcIssuerA, true)
		appB := federatedRobotShortName(applicationPullRobotScope(oidcFederationNamespace, defaultComponentApplication), oidcIssuerB, true)
		namespaceRobot := namespaceRobotName(oidcFederationNamespace)

		Expect(imageRepository.Status.Credentials.PushRobotAccountName).To(HavePrefix(sanitizeNameForQuay(repoPath) + "_"))
		Expect(imageRepository.Status.Credentials.PushRobotAccountName).NotTo(Equal(pushA))
		Expect(imageRepository.Status.Credentials.PushRobotAccountName).NotTo(HavePrefix("k"))

		componentSubject := fmt.Sprintf("system:serviceaccount:%s:%s", oidcFederationNamespace, saName)
		spiffeSubject := fmt.Sprintf("spiffe://example.org/ns/%s/sa/%s", oidcFederationNamespace, saName)
		integrationSubject := fmt.Sprintf("system:serviceaccount:%s:integration-test-%s", oidcFederationNamespace, defaultComponentApplication)

		Eventually(func() []string { return spy.createdRobots() }, timeout, interval).Should(ContainElements(
			pushA, pullA, pushB, pullB, appA, appB, namespaceRobot,
		))
		Eventually(func() []string { return spy.federationRobots() }, timeout, interval).Should(ContainElements(pushA, pullA, appA, appB))
		Expect(spy.federationRobots()).NotTo(ContainElement(namespaceRobot))

		Expect(subjectsForRobot(spy.replacements(), pushA)).To(ConsistOf(componentSubject, spiffeSubject))
		Expect(subjectsForRobot(spy.replacements(), pullA)).To(ConsistOf(componentSubject, spiffeSubject))
		Expect(subjectsForRobot(spy.replacements(), pushB)).To(ConsistOf(componentSubject))
		Expect(subjectsForRobot(spy.replacements(), appA)).To(ConsistOf(integrationSubject))
		Expect(subjectsForRobot(spy.replacements(), appA)).NotTo(ContainElement(componentSubject))
		Expect(subjectsForRobot(spy.replacements(), pushA)).NotTo(ContainElement(integrationSubject))
		Expect(audiencesForRobot(spy.replacements(), pushB)).To(ContainElements("quay.example.com", "spoke.example.com"))

		Expect(spy.hasPermission(pushA, true)).To(BeTrue())
		Expect(spy.hasPermission(pullA, false)).To(BeTrue())
		Expect(spy.hasPermission(appA, false)).To(BeTrue())
		Expect(spy.hasPermission(namespaceRobot, false)).To(BeTrue())
		Expect(spy.hasPermission(namespaceRobot, true)).To(BeFalse())

		pushSecretKey := types.NamespacedName{Name: imageRepository.Status.Credentials.PushSecretName, Namespace: oidcFederationNamespace}
		pullSecretKey := types.NamespacedName{Name: imageRepository.Status.Credentials.PullSecretName, Namespace: oidcFederationNamespace}
		namespaceSecretKey := types.NamespacedName{Name: namespacePullSecretName, Namespace: oidcFederationNamespace}
		Expect(waitSecretExist(pushSecretKey)).NotTo(BeNil())
		Expect(waitSecretExist(pullSecretKey)).NotTo(BeNil())
		Expect(waitSecretExist(namespaceSecretKey)).NotTo(BeNil())

		Eventually(func() []string {
			return serviceAccountSecretNames(oidcFederationNamespace, saName)
		}, timeout, interval).Should(ContainElements(pushSecretKey.Name, namespacePullSecretName))
	})

	It("federates robots and does not write secrets when the flag is on", func() {
		testOIDCSettings.SetIdentities(oidcTwoIssuerIdentities())
		testOIDCSettings.SetDisableLongLivedRobotSecrets(true)
		repoKey, componentName, saName := createFederatedImageRepository("oidc-on", &repoKeys, &componentKeys, &saKeys)

		Eventually(func() []string {
			return getImageRepository(repoKey).Status.Credentials.OIDCIssuers
		}, timeout, interval).Should(Equal([]string{oidcIssuerA, oidcIssuerB}))

		repoPath := oidcFederationNamespace + "/" + componentName
		pushA := federatedRobotShortName(repoPath, oidcIssuerA, false)
		namespaceRobot := namespaceRobotName(oidcFederationNamespace)
		Eventually(func() []string { return spy.federationRobots() }, timeout, interval).Should(ContainElement(pushA))
		Eventually(func() []string { return spy.createdRobots() }, timeout, interval).Should(ContainElement(namespaceRobot))
		Expect(spy.federationRobots()).NotTo(ContainElement(namespaceRobot))
		Expect(spy.hasPermission(namespaceRobot, false)).To(BeTrue())
		Expect(spy.hasPermission(namespaceRobot, true)).To(BeFalse())

		imageRepository := getImageRepository(repoKey)
		perRepoSecrets := []types.NamespacedName{
			{Name: imageRepository.Name + "-img-push", Namespace: oidcFederationNamespace},
			{Name: imageRepository.Name + "-img-pull", Namespace: oidcFederationNamespace},
		}
		Consistently(func() bool {
			for _, key := range perRepoSecrets {
				err := k8sClient.Get(ctx, key, &corev1.Secret{})
				if !k8sErrors.IsNotFound(err) {
					return false
				}
			}
			return true
		}, ensureTimeout, interval).Should(BeTrue())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: namespacePullSecretName, Namespace: oidcFederationNamespace}, &corev1.Secret{})).To(Succeed())
		Eventually(func() []string {
			return serviceAccountSecretNames(oidcFederationNamespace, saName)
		}, timeout, interval).Should(ContainElement(namespacePullSecretName))
		Expect(serviceAccountSecretNames(oidcFederationNamespace, saName)).NotTo(ContainElement(imageRepository.Name + "-img-push"))

		regenerate := true
		Eventually(func() error {
			current := &irv1alpha1.ImageRepository{}
			if err := k8sClient.Get(ctx, repoKey, current); err != nil {
				return err
			}
			if current.Spec.Credentials == nil {
				current.Spec.Credentials = &irv1alpha1.ImageCredentials{}
			}
			current.Spec.Credentials.RegenerateToken = &regenerate
			return k8sClient.Update(ctx, current)
		}, timeout, interval).Should(Succeed())
		Eventually(func() bool {
			current := getImageRepository(repoKey)
			return current.Spec.Credentials == nil || current.Spec.Credentials.RegenerateToken == nil
		}, timeout, interval).Should(BeTrue())
		Expect(k8sErrors.IsNotFound(k8sClient.Get(ctx, perRepoSecrets[0], &corev1.Secret{}))).To(BeTrue())
	})

	It("does not call federation when no identities are configured", func() {
		repoKey, _, _ := createFederatedImageRepository("oidc-empty", &repoKeys, &componentKeys, &saKeys)
		Eventually(func() irv1alpha1.ImageRepositoryState {
			return getImageRepository(repoKey).Status.State
		}, timeout, interval).Should(Equal(irv1alpha1.ImageRepositoryStateReady))

		Consistently(func() int {
			return spy.federationCallCount()
		}, ensureTimeout, interval).Should(Equal(0))
		Expect(getImageRepository(repoKey).Status.Credentials.OIDCIssuers).To(BeEmpty())

		imageRepository := getImageRepository(repoKey)
		Expect(waitSecretExist(types.NamespacedName{
			Name: imageRepository.Status.Credentials.PushSecretName, Namespace: oidcFederationNamespace,
		})).NotTo(BeNil())
	})

	It("deletes robots for an issuer removed from the identities file", func() {
		testOIDCSettings.SetIdentities(oidcTwoIssuerIdentities())
		repoKey, componentName, _ := createFederatedImageRepository("oidc-remove", &repoKeys, &componentKeys, &saKeys)
		Eventually(func() []string {
			return getImageRepository(repoKey).Status.Credentials.OIDCIssuers
		}, timeout, interval).Should(Equal([]string{oidcIssuerA, oidcIssuerB}))

		repoPath := oidcFederationNamespace + "/" + componentName
		pushA := federatedRobotShortName(repoPath, oidcIssuerA, false)
		pullA := federatedRobotShortName(repoPath, oidcIssuerA, true)
		pushB := federatedRobotShortName(repoPath, oidcIssuerB, false)
		pullB := federatedRobotShortName(repoPath, oidcIssuerB, true)
		appA := federatedRobotShortName(applicationPullRobotScope(oidcFederationNamespace, defaultComponentApplication), oidcIssuerA, true)
		appB := federatedRobotShortName(applicationPullRobotScope(oidcFederationNamespace, defaultComponentApplication), oidcIssuerB, true)

		testOIDCSettings.SetIdentities(oidcIssuerAIdentities())
		requestImageRepositoryReconcile(repoKey)
		Eventually(func() []string {
			return getImageRepository(repoKey).Status.Credentials.OIDCIssuers
		}, timeout, interval).Should(Equal([]string{oidcIssuerA}))
		Eventually(func() []string { return spy.deletedRobots() }, timeout, interval).Should(ContainElements(pushB, pullB, appB))
		Expect(spy.deletedRobots()).NotTo(ContainElement(pushA))
		Expect(spy.deletedRobots()).NotTo(ContainElement(pullA))
		Expect(spy.deletedRobots()).NotTo(ContainElement(appA))
	})

	It("replaces federation when one of two subjects on an issuer is removed", func() {
		testOIDCSettings.SetIdentities(oidcSharedIssuerIdentities())
		repoKey, componentName, saName := createFederatedImageRepository("oidc-subjects", &repoKeys, &componentKeys, &saKeys)
		repoPath := oidcFederationNamespace + "/" + componentName
		pushA := federatedRobotShortName(repoPath, oidcIssuerA, false)
		componentSubject := fmt.Sprintf("system:serviceaccount:%s:%s", oidcFederationNamespace, saName)
		spiffeSubject := fmt.Sprintf("spiffe://example.org/ns/%s/sa/%s", oidcFederationNamespace, saName)

		Eventually(func() []string {
			return subjectsForRobot(spy.replacements(), pushA)
		}, timeout, interval).Should(ConsistOf(componentSubject, spiffeSubject))

		testOIDCSettings.SetIdentities([]OIDCIdentity{{
			Issuer:          oidcIssuerA,
			SubjectTemplate: "system:serviceaccount:{{.Namespace}}:{{.ServiceAccount}}",
			Audiences:       []string{"quay.example.com"},
		}})
		requestImageRepositoryReconcile(repoKey)
		Eventually(func() []string {
			return subjectsForRobot(spy.replacements(), pushA)
		}, timeout, interval).Should(ConsistOf(componentSubject))
		Expect(spy.deletedRobots()).NotTo(ContainElement(pushA))
	})
})

func oidcTwoIssuerIdentities() []OIDCIdentity {
	return []OIDCIdentity{
		{
			Issuer:                         oidcIssuerA,
			SubjectTemplate:                "system:serviceaccount:{{.Namespace}}:{{.ServiceAccount}}",
			IntegrationTestSubjectTemplate: "system:serviceaccount:{{.Namespace}}:integration-test-{{.Application}}",
			Audiences:                      []string{"quay.example.com"},
		},
		{
			Issuer:          oidcIssuerA,
			SubjectTemplate: "spiffe://example.org/ns/{{.Namespace}}/sa/{{.ServiceAccount}}",
			Audiences:       []string{"quay.example.com"},
		},
		{
			Issuer:                         oidcIssuerB,
			SubjectTemplate:                "system:serviceaccount:{{.Namespace}}:{{.ServiceAccount}}",
			IntegrationTestSubjectTemplate: "system:serviceaccount:{{.Namespace}}:integration-test-{{.Application}}",
			Audiences:                      []string{"quay.example.com", "spoke.example.com"},
		},
	}
}

func oidcIssuerAIdentities() []OIDCIdentity {
	return []OIDCIdentity{{
		Issuer:                         oidcIssuerA,
		SubjectTemplate:                "system:serviceaccount:{{.Namespace}}:{{.ServiceAccount}}",
		IntegrationTestSubjectTemplate: "system:serviceaccount:{{.Namespace}}:integration-test-{{.Application}}",
		Audiences:                      []string{"quay.example.com"},
	}}
}

func oidcSharedIssuerIdentities() []OIDCIdentity {
	return []OIDCIdentity{
		{
			Issuer:          oidcIssuerA,
			SubjectTemplate: "system:serviceaccount:{{.Namespace}}:{{.ServiceAccount}}",
			Audiences:       []string{"quay.example.com"},
		},
		{
			Issuer:          oidcIssuerA,
			SubjectTemplate: "spiffe://example.org/ns/{{.Namespace}}/sa/{{.ServiceAccount}}",
			Audiences:       []string{"quay.example.com"},
		},
	}
}

func createFederatedImageRepository(componentName string, repoKeys, componentKeys *[]types.NamespacedName, saKeys *[]types.NamespacedName) (types.NamespacedName, string, string) {
	componentKey := types.NamespacedName{Name: componentName, Namespace: oidcFederationNamespace}
	*componentKeys = append(*componentKeys, componentKey)
	createComponent(componentConfig{ComponentKey: componentKey})

	saName := getComponentSaName(componentName)
	saKey := types.NamespacedName{Name: saName, Namespace: oidcFederationNamespace}
	*saKeys = append(*saKeys, saKey)
	createServiceAccount(oidcFederationNamespace, saName)

	repoKey := types.NamespacedName{Name: "ir-" + componentName, Namespace: oidcFederationNamespace}
	*repoKeys = append(*repoKeys, repoKey)
	createImageRepository(imageRepositoryConfig{
		ResourceKey: &repoKey,
		Labels: map[string]string{
			ComponentNameLabelName:   componentName,
			ApplicationNameLabelName: defaultComponentApplication,
		},
	})
	return repoKey, componentName, saName
}

func requestImageRepositoryReconcile(key types.NamespacedName) {
	oidcReconcileTick++
	annotationValue := fmt.Sprintf("%d", oidcReconcileTick)
	Eventually(func() error {
		current := &irv1alpha1.ImageRepository{}
		if err := k8sClient.Get(ctx, key, current); err != nil {
			return err
		}
		if current.Annotations == nil {
			current.Annotations = map[string]string{}
		}
		current.Annotations["build.konflux-ci.dev/oidc-test-reconcile"] = annotationValue
		return k8sClient.Update(ctx, current)
	}, timeout, interval).Should(Succeed())
}

var oidcReconcileTick int

func namespaceRobotName(namespace string) string {
	kubeSystem := getNamespace(kubeSystemNamespace)
	return sanitizeNameForQuay(fmt.Sprintf("%s_%s", namespace, kubeSystem.UID))
}

func serviceAccountSecretNames(namespace, name string) []string {
	serviceAccount := getServiceAccount(namespace, name)
	names := make([]string, 0, len(serviceAccount.Secrets))
	for _, secret := range serviceAccount.Secrets {
		names = append(names, secret.Name)
	}
	return names
}

func subjectsForRobot(calls []oidcFederationCall, robot string) []string {
	var subjects []string
	for _, call := range calls {
		if call.robot != robot {
			continue
		}
		subjects = subjects[:0]
		for _, entry := range call.entries {
			subjects = append(subjects, entry.Subject)
		}
	}
	return subjects
}

func audiencesForRobot(calls []oidcFederationCall, robot string) []string {
	var audiences []string
	for _, call := range calls {
		if call.robot != robot {
			continue
		}
		audiences = audiences[:0]
		for _, entry := range call.entries {
			audiences = append(audiences, entry.Audiences...)
		}
	}
	return audiences
}

type oidcFederationCall struct {
	robot   string
	entries []quay.RobotFederationConfig
}

type oidcPermission struct {
	account string
	write   bool
}

type oidcQuaySpy struct {
	mu          sync.Mutex
	created     []string
	deleted     []string
	replaced    []oidcFederationCall
	fedRobots   []string
	fedCalls    int
	permissions []oidcPermission
}

func newOIDCQuaySpy() *oidcQuaySpy {
	return &oidcQuaySpy{}
}

func (s *oidcQuaySpy) install() {
	quay.ResetTestQuayClient()
	quay.GetRobotAccountFunc = func(organization, robotName string) (*quay.RobotAccount, error) {
		return nil, nil
	}
	quay.CreateRobotAccountFunc = func(organization, robotName string) (*quay.RobotAccount, error) {
		s.mu.Lock()
		s.created = append(s.created, robotName)
		s.mu.Unlock()
		return &quay.RobotAccount{Name: robotName, Token: "token"}, nil
	}
	quay.DeleteRobotAccountFunc = func(organization, robotName string) (bool, error) {
		s.mu.Lock()
		s.deleted = append(s.deleted, robotName)
		s.mu.Unlock()
		return true, nil
	}
	quay.ListPermissionsForRepositoryFunc = func(organization, imageRepository string) (map[string]quay.UserAccount, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		permissions := map[string]quay.UserAccount{}
		for _, permission := range s.permissions {
			role := "read"
			if permission.write {
				role = "write"
			}
			permissions[permission.account] = quay.UserAccount{Name: permission.account, IsRobot: true, Role: role}
		}
		return permissions, nil
	}
	quay.GetAllRobotAccountsFunc = func(organization string) ([]quay.RobotAccount, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		robots := make([]quay.RobotAccount, 0, len(s.created))
		for _, name := range s.created {
			robots = append(robots, quay.RobotAccount{Name: name})
		}
		return robots, nil
	}
	quay.AddPermissionsForRepositoryToAccountFunc = func(organization, imageRepository, accountName string, isRobot, isWrite bool) error {
		s.mu.Lock()
		s.permissions = append(s.permissions, oidcPermission{account: accountName, write: isWrite})
		s.mu.Unlock()
		return nil
	}
	quay.GetRobotFederationFunc = func(organization, robotName string) ([]quay.RobotFederationConfig, error) {
		s.recordFederation(robotName, nil)
		return []quay.RobotFederationConfig{}, nil
	}
	quay.ReplaceRobotFederationFunc = func(organization, robotName string, entries []quay.RobotFederationConfig) error {
		copied := append([]quay.RobotFederationConfig(nil), entries...)
		s.recordFederation(robotName, copied)
		return nil
	}
	quay.DeleteRobotFederationFunc = func(organization, robotName string) error {
		s.recordFederation(robotName, nil)
		return nil
	}
}

func (s *oidcQuaySpy) recordFederation(robot string, entries []quay.RobotFederationConfig) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fedCalls++
	s.fedRobots = append(s.fedRobots, robot)
	if entries != nil {
		s.replaced = append(s.replaced, oidcFederationCall{robot: robot, entries: entries})
	}
}

func (s *oidcQuaySpy) createdRobots() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.created...)
}

func (s *oidcQuaySpy) deletedRobots() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.deleted...)
}

func (s *oidcQuaySpy) federationRobots() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.fedRobots...)
}

func (s *oidcQuaySpy) federationCallCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fedCalls
}

func (s *oidcQuaySpy) replacements() []oidcFederationCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]oidcFederationCall(nil), s.replaced...)
}

func (s *oidcQuaySpy) hasPermission(account string, write bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, permission := range s.permissions {
		if permission.account == account && permission.write == write {
			return true
		}
	}
	return false
}
