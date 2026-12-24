package e2e

import (
	"fmt"
	"strings"
	"time"

	"github.com/devfile/library/v2/pkg/util"
	applicationApi "github.com/konflux-ci/application-api/api/konflux/v1alpha1"
	"github.com/konflux-ci/build-service/e2e-tests/pkg/clients/git"
	"github.com/konflux-ci/build-service/e2e-tests/pkg/constants"
	"github.com/konflux-ci/build-service/e2e-tests/pkg/framework"
	"github.com/konflux-ci/build-service/e2e-tests/pkg/utils"
	"github.com/konflux-ci/build-service/e2e-tests/pkg/utils/buildutils"
	. "github.com/onsi/ginkgo/v2" //nolint:staticcheck
	. "github.com/onsi/gomega"    //nolint:staticcheck
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

var _ = framework.ImageControllerSuiteDescribe("OIDC federation", Label("image-controller", "oidc-federation"), func() {
	var f *framework.Framework
	var err error
	defer GinkgoRecover()

	Describe("federated robots per issuer", Ordered, func() {
		var (
			testNamespace, imageRepositoryName, imageRepoName string
			componentName, applicationName                    string
			targetRepoName, testRepoUrl, testVersionName      string
			gitClient                                         git.Client
			legacyPullRobot, legacyPushRobot                  string
			pullSecret, pushSecret, namespacePullSecret       *corev1.Secret
			federatedPushA, federatedPullA                    string
			federatedPushB, federatedPullB                    string
			appPullA, appPullB                                string
		)

		BeforeAll(func() {
			f, err = framework.NewFramework(utils.GetGeneratedNamespace(constants.ImageControllerE2ETestNamespacePrefix))
			Expect(err).NotTo(HaveOccurred())
			gitClient, err = f.AsKubeAdmin.CommonController.GitClients.Get(git.GitHubProvider)
			Expect(err).NotTo(HaveOccurred())
			testNamespace = f.TestNamespace
			imageRepositoryName = "oidc-image-repo-" + util.GenerateRandomString(4)
			componentName = "oidc-comp-" + util.GenerateRandomString(4)
			applicationName = "oidc-app-" + util.GenerateRandomString(4)
			testVersionName = "latest"
		})

		AfterAll(func() {
			if f == nil || CurrentSpecReport().Failed() {
				return
			}
			Expect(f.AsKubeAdmin.CommonController.DeleteComponent(componentName, testNamespace)).ShouldNot(HaveOccurred(), fmt.Sprintf("failed to delete component %s", componentName))
			Expect(f.AsKubeAdmin.CommonController.DeleteImageRepositoryCR(imageRepositoryName, testNamespace)).ShouldNot(HaveOccurred(), fmt.Sprintf("failed to delete imagerepository %s", imageRepositoryName))
			Expect(gitClient.DeleteRepositoryIfExists(targetRepoName)).ShouldNot(HaveOccurred(), fmt.Sprintf("failed to delete repository: %s", targetRepoName))
		})

		It("component is created successfully", func() {
			targetRepoName = fmt.Sprintf("%s-%s", constants.SampleTestRepoName, util.GenerateRandomString(4))
			err = gitClient.ForkRepository(constants.SampleTestRepoName, targetRepoName)
			Expect(err).ShouldNot(HaveOccurred(), fmt.Sprintf("failed to fork repository: %s", targetRepoName))
			testRepoUrl = fmt.Sprintf("https://github.com/%s/%s", githubOrg, targetRepoName)

			_, err = f.AsKubeAdmin.CommonController.CreateComponent(&applicationApi.Component{
				ObjectMeta: metav1.ObjectMeta{Name: componentName, Namespace: testNamespace},
				Spec: applicationApi.ComponentSpec{
					Source: applicationApi.ComponentSource{
						GitURL: testRepoUrl,
						Versions: []applicationApi.ComponentVersion{{
							Name:     testVersionName,
							Revision: "main",
						}},
					},
				},
			})
			Expect(err).ShouldNot(HaveOccurred(), fmt.Sprintf("failed to create component %q", componentName))
		})

		It("creates a component-linked ImageRepository with an application label", func() {
			_, err = f.AsKubeAdmin.CommonController.CreateImageRepositoryCR(imageRepositoryName, testNamespace, "public", "", componentName, true, false)
			Expect(err).ShouldNot(HaveOccurred(), fmt.Sprintf("failed to create image repository cr: %q", imageRepositoryName))

			err = patchImageRepositoryLabels(f, imageRepositoryName, testNamespace, map[string]string{
				componentLabel:   componentName,
				applicationLabel: applicationName,
			})
			Expect(err).ShouldNot(HaveOccurred(), "failed to set application label on ImageRepository")

			err = f.AsKubeAdmin.CommonController.WaitForImageRepositoryToBeReady(imageRepositoryName, testNamespace)
			Expect(err).ShouldNot(HaveOccurred(), fmt.Sprintf("failed while waiting for image repository %q to be ready", imageRepositoryName))

			imageRepoName, err = f.AsKubeAdmin.CommonController.GetImageNameFromImageRepositoryCR(testNamespace, imageRepositoryName)
			Expect(err).ShouldNot(HaveOccurred())
			Expect(imageRepoName).To(Equal(testNamespace + "/" + componentName))
		})

		It("component version onboarding succeeds", func() {
			err = f.AsKubeAdmin.CommonController.WaitForComponentVersionOnboardingToSucceed(componentName, testNamespace, testVersionName)
			Expect(err).ShouldNot(HaveOccurred(), fmt.Sprintf("failed while checking component %q version status to succeeded", componentName))
		})

		It("records both configured issuers on status without an oidc-message", func() {
			waitForOIDCIssuers(f, imageRepositoryName, testNamespace, e2eOIDCIssuers)
		})

		It("creates per-issuer push and pull robots with exact federation entries", func() {
			wantSubject := componentBuildSubject(testNamespace, componentName)
			wantAudiences := []string{oidcE2EAudience}

			federatedPushA = federatedRobotShortName(imageRepoName, oidcE2EIssuerA, false)
			federatedPullA = federatedRobotShortName(imageRepoName, oidcE2EIssuerA, true)
			federatedPushB = federatedRobotShortName(imageRepoName, oidcE2EIssuerB, false)
			federatedPullB = federatedRobotShortName(imageRepoName, oidcE2EIssuerB, true)

			for _, robot := range []string{federatedPushA, federatedPullA, federatedPushB, federatedPullB} {
				Eventually(func() bool {
					exists, checkErr := buildutils.DoesRobotAccountExistInQuay(robot)
					if checkErr != nil {
						GinkgoWriter.Printf("robot %s existence check failed: %v\n", robot, checkErr)
						return false
					}
					return exists
				}, 2*time.Minute, 10*time.Second).Should(BeTrue(), "federated robot %s should exist", robot)
			}

			expectFederationExact(federatedPushA, oidcE2EIssuerA, wantSubject, wantAudiences)
			expectFederationExact(federatedPullA, oidcE2EIssuerA, wantSubject, wantAudiences)
			expectFederationExact(federatedPushB, oidcE2EIssuerB, wantSubject, wantAudiences)
			expectFederationExact(federatedPullB, oidcE2EIssuerB, wantSubject, wantAudiences)
			expectRepositoryRole(imageRepoName, federatedPushA, "write")
			expectRepositoryRole(imageRepoName, federatedPullA, "read")
			expectRepositoryRole(imageRepoName, federatedPushB, "write")
			expectRepositoryRole(imageRepoName, federatedPullB, "read")
		})

		It("creates an application pull robot per issuer for the integration-test subject", func() {
			wantSubject := integrationTestSubject(testNamespace, applicationName)
			wantAudiences := []string{oidcE2EAudience}
			appScope := applicationPullRobotScope(testNamespace, applicationName)
			appPullA = federatedRobotShortName(appScope, oidcE2EIssuerA, true)
			appPullB = federatedRobotShortName(appScope, oidcE2EIssuerB, true)

			Eventually(func() bool {
				exists, checkErr := buildutils.DoesRobotAccountExistInQuay(appPullA)
				if checkErr != nil {
					GinkgoWriter.Printf("app pull robot %s existence check failed: %v\n", appPullA, checkErr)
					return false
				}
				return exists
			}, 2*time.Minute, 10*time.Second).Should(BeTrue(), "application pull robot %s should exist", appPullA)
			Eventually(func() bool {
				exists, checkErr := buildutils.DoesRobotAccountExistInQuay(appPullB)
				if checkErr != nil {
					GinkgoWriter.Printf("app pull robot %s existence check failed: %v\n", appPullB, checkErr)
					return false
				}
				return exists
			}, 2*time.Minute, 10*time.Second).Should(BeTrue(), "application pull robot %s should exist", appPullB)

			expectFederationExact(appPullA, oidcE2EIssuerA, wantSubject, wantAudiences)
			expectFederationExact(appPullB, oidcE2EIssuerB, wantSubject, wantAudiences)
			expectRepositoryRole(imageRepoName, appPullA, "read")
			expectRepositoryRole(imageRepoName, appPullB, "read")
		})

		It("keeps legacy random-suffix robots and long-lived secrets", func() {
			legacyPullRobot, legacyPushRobot, err = getLegacyRobotAccountsFromIR(f, imageRepositoryName, testNamespace)
			Expect(err).NotTo(HaveOccurred())
			Expect(legacyPullRobot).NotTo(BeEmpty())
			Expect(legacyPushRobot).NotTo(BeEmpty())
			Expect(legacyPushRobot).NotTo(Equal(federatedPushA))
			Expect(legacyPullRobot).NotTo(Equal(federatedPullA))

			legacyPullExists, err := buildutils.DoesRobotAccountExistInQuay(legacyPullRobot)
			Expect(err).NotTo(HaveOccurred())
			Expect(legacyPullExists).To(BeTrue())
			legacyPushExists, err := buildutils.DoesRobotAccountExistInQuay(legacyPushRobot)
			Expect(err).NotTo(HaveOccurred())
			Expect(legacyPushExists).To(BeTrue())

			pullSecret, pushSecret, namespacePullSecret = ValidateInClusterResources(f, testNamespace, imageRepositoryName)
			Expect(pullSecret).NotTo(BeNil())
			Expect(pushSecret).NotTo(BeNil())
			Expect(namespacePullSecret).NotTo(BeNil())
		})

		It("does not federate the namespace-wide pull robot", func() {
			CheckNamespacePullRobotAccountExists(f, testNamespace)
			nsRobot := getNamespacePullRobotShortName(f, testNamespace)
			Eventually(func(g Gomega) {
				entries, fedErr := getRobotFederation(nsRobot)
				g.Expect(fedErr).NotTo(HaveOccurred())
				g.Expect(entries).To(BeEmpty(), "namespace pull robot must not have federation entries: %#v", entries)
			}, 2*time.Minute, 10*time.Second).Should(Succeed())
		})

		It("deletes federated robots when the ImageRepository is removed", func() {
			err = f.AsKubeAdmin.CommonController.DeleteImageRepositoryCR(imageRepositoryName, testNamespace)
			Expect(err).ShouldNot(HaveOccurred())

			robots := []string{federatedPushA, federatedPullA, federatedPushB, federatedPullB, legacyPullRobot, legacyPushRobot}
			for _, robot := range robots {
				Eventually(func() bool {
					exists, checkErr := buildutils.DoesRobotAccountExistInQuay(robot)
					if checkErr != nil {
						GinkgoWriter.Printf("robot %s cleanup check failed: %v\n", robot, checkErr)
						return true
					}
					return exists
				}, 2*time.Minute, 10*time.Second).Should(BeFalse(), "robot %s should be deleted", robot)
			}
			for _, robot := range []string{appPullA, appPullB} {
				exists, checkErr := buildutils.DoesRobotAccountExistInQuay(robot)
				Expect(checkErr).NotTo(HaveOccurred())
				Expect(exists).To(BeTrue(), "application pull robot %s should remain after the repository permission is removed", robot)
				expectRepositoryPermissionAbsent(imageRepoName, robot)
			}

			Eventually(func() error {
				_, getErr := f.AsKubeAdmin.CommonController.GetSecret(testNamespace, pullSecret.Name)
				if getErr == nil {
					return fmt.Errorf("pull secret %s still exists", pullSecret.Name)
				}
				if !apierrors.IsNotFound(getErr) && !strings.Contains(getErr.Error(), "not found") {
					return getErr
				}
				_, getErr = f.AsKubeAdmin.CommonController.GetSecret(testNamespace, pushSecret.Name)
				if getErr == nil {
					return fmt.Errorf("push secret %s still exists", pushSecret.Name)
				}
				if !apierrors.IsNotFound(getErr) && !strings.Contains(getErr.Error(), "not found") {
					return getErr
				}
				return nil
			}, 2*time.Minute, 5*time.Second).Should(Succeed())
		})
	})
})
