package e2e

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/konflux-ci/build-service/e2e-tests/pkg/constants"
	"github.com/konflux-ci/build-service/e2e-tests/pkg/framework"
	"github.com/konflux-ci/build-service/e2e-tests/pkg/utils"
	"github.com/konflux-ci/build-service/e2e-tests/pkg/utils/buildutils"
	. "github.com/onsi/gomega" //nolint:staticcheck
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

const (
	oidcE2EIssuerA     = "https://oidc.e2e.example"
	oidcE2EIssuerB     = "https://oidc.e2e-b.example"
	oidcE2EAudience    = "quay.e2e.example"
	applicationLabel   = "appstudio.redhat.com/application"
	componentLabel     = "build.konflux-ci.dev/component"
	applicationScopePF = "application\n"
)

// e2eOIDCIssuers matches e2e-tests/testdata/oidc-identities.yaml.
var e2eOIDCIssuers = []string{oidcE2EIssuerA, oidcE2EIssuerB}

type robotFederationEntry struct {
	ID        string   `json:"id,omitempty"`
	Issuer    string   `json:"issuer"`
	Subject   string   `json:"subject"`
	Audiences []string `json:"audiences"`
}

// federatedRobotShortName mirrors internal/controller.federatedRobotShortName.
// scope is the repository path or applicationPullRobotScope. issuer is exact.
func federatedRobotShortName(scope, issuer string, isPull bool) string {
	issuerSum := sha256.Sum256([]byte(issuer))
	scopeSum := sha256.Sum256([]byte(scope))
	name := "k" + hex.EncodeToString(issuerSum[:5]) + "_" + hex.EncodeToString(scopeSum[:10])
	if isPull {
		name += "_pull"
	}
	return name
}

// applicationPullRobotScope mirrors internal/controller.applicationPullRobotScope.
func applicationPullRobotScope(namespace, applicationName string) string {
	return applicationScopePF + namespace + "\n" + applicationName
}

func componentBuildSubject(namespace, componentName string) string {
	return fmt.Sprintf("system:serviceaccount:%s:build-pipeline-%s", namespace, componentName)
}

func integrationTestSubject(namespace, applicationName string) string {
	return fmt.Sprintf("system:serviceaccount:%s:integration-test-%s", namespace, applicationName)
}

func imageRepositoryGVK() schema.GroupVersionKind {
	return schema.GroupVersionKind{
		Group:   "konflux-ci.dev",
		Version: "v1alpha1",
		Kind:    "ImageRepository",
	}
}

func getImageRepositoryUnstructured(f *framework.Framework, name, namespace string) (*unstructured.Unstructured, error) {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(imageRepositoryGVK())
	err := f.AsKubeAdmin.CommonController.KubeRest().Get(context.Background(), types.NamespacedName{Name: name, Namespace: namespace}, u)
	return u, err
}

func getOIDCIssuersFromIR(f *framework.Framework, name, namespace string) ([]string, string, error) {
	u, err := getImageRepositoryUnstructured(f, name, namespace)
	if err != nil {
		return nil, "", err
	}
	issuers, found, err := unstructured.NestedStringSlice(u.Object, "status", "credentials", "oidc-issuers")
	if err != nil {
		return nil, "", err
	}
	if !found {
		issuers = nil
	}
	message, _, _ := unstructured.NestedString(u.Object, "status", "credentials", "oidc-message")
	return issuers, message, nil
}

func getLegacyRobotAccountsFromIR(f *framework.Framework, name, namespace string) (pull, push string, err error) {
	u, err := getImageRepositoryUnstructured(f, name, namespace)
	if err != nil {
		return "", "", err
	}
	push, _, _ = unstructured.NestedString(u.Object, "status", "credentials", "push-robot-account")
	pull, _, _ = unstructured.NestedString(u.Object, "status", "credentials", "pull-robot-account")
	return pull, push, nil
}

func patchImageRepositoryLabels(f *framework.Framework, name, namespace string, labels map[string]string) error {
	var last error
	for attempt := 0; attempt < 5; attempt++ {
		u, err := getImageRepositoryUnstructured(f, name, namespace)
		if err != nil {
			return err
		}
		existing := u.GetLabels()
		if existing == nil {
			existing = map[string]string{}
		}
		for k, v := range labels {
			existing[k] = v
		}
		u.SetLabels(existing)
		last = f.AsKubeAdmin.CommonController.KubeRest().Update(context.Background(), u)
		if last == nil || !apierrors.IsConflict(last) {
			return last
		}
		time.Sleep(time.Second)
	}
	return last
}

func expectRepositoryPermissionAbsent(repoPath, robotShort string) {
	Eventually(func(g Gomega) {
		_, err := getRobotRepositoryRole(repoPath, robotShort)
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(ContainSubstring("status 404"))
	}, 2*time.Minute, 10*time.Second).Should(Succeed())
}

func expectRepositoryRole(repoPath, robotShort, wantRole string) {
	Eventually(func(g Gomega) {
		role, err := getRobotRepositoryRole(repoPath, robotShort)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(role).To(Equal(wantRole))
	}, 2*time.Minute, 10*time.Second).Should(Succeed())
}

func getRobotRepositoryRole(repoPath, robotShort string) (string, error) {
	token := quayOrgToken()
	if token == "" {
		return "", fmt.Errorf("DEFAULT_QUAY_ORG_TOKEN is empty")
	}
	login := quayOrgName() + "+" + robotShort
	url := fmt.Sprintf("%s/repository/%s/%s/permissions/user/%s", strings.TrimRight(quayAPIURL(), "/"), quayOrgName(), repoPath, login)
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("get permission for %s on %s: status %d: %s", robotShort, repoPath, resp.StatusCode, string(body))
	}
	var parsed struct {
		Role string `json:"role"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", err
	}
	return parsed.Role, nil
}

func quayAPIURL() string {
	return utils.GetEnv("QUAY_API_URL", "https://quay.io/api/v1")
}

func quayOrgName() string {
	return utils.GetEnv("DEFAULT_QUAY_ORG", "redhat-appstudio-qe")
}

func quayOrgToken() string {
	return os.Getenv("DEFAULT_QUAY_ORG_TOKEN")
}

// getRobotFederation reads Quay's federation document for a robot short name.
// A 404 means no federation document (empty list).
func getRobotFederation(shortName string) ([]robotFederationEntry, error) {
	token := quayOrgToken()
	if token == "" {
		return nil, fmt.Errorf("DEFAULT_QUAY_ORG_TOKEN is empty")
	}
	url := fmt.Sprintf("%s/organization/%s/robots/%s/federation", strings.TrimRight(quayAPIURL(), "/"), quayOrgName(), shortName)
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")

	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusNotFound {
		return []robotFederationEntry{}, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("get robot federation for %s: status %d: %s", shortName, resp.StatusCode, string(body))
	}
	body = []byte(strings.TrimSpace(string(body)))
	if len(body) == 0 || string(body) == "null" {
		return []robotFederationEntry{}, nil
	}
	if body[0] == '[' {
		var entries []robotFederationEntry
		if err := json.Unmarshal(body, &entries); err != nil {
			return nil, err
		}
		if entries == nil {
			return []robotFederationEntry{}, nil
		}
		return entries, nil
	}
	var wrapped struct {
		FederationConfig []robotFederationEntry `json:"federation_config"`
	}
	if err := json.Unmarshal(body, &wrapped); err != nil {
		return nil, err
	}
	if wrapped.FederationConfig == nil {
		return []robotFederationEntry{}, nil
	}
	return wrapped.FederationConfig, nil
}

func expectFederationExact(shortName, wantIssuer, wantSubject string, wantAudiences []string) {
	Eventually(func(g Gomega) {
		entries, err := getRobotFederation(shortName)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(entries).To(HaveLen(1), "robot %s federation: %#v", shortName, entries)
		g.Expect(entries[0].Issuer).To(Equal(wantIssuer))
		g.Expect(entries[0].Subject).To(Equal(wantSubject))
		g.Expect(entries[0].Audiences).To(Equal(wantAudiences))
	}, 2*time.Minute, 10*time.Second).Should(Succeed())
}

func waitForOIDCIssuers(f *framework.Framework, name, namespace string, want []string) {
	Eventually(func(g Gomega) {
		issuers, message, err := getOIDCIssuersFromIR(f, name, namespace)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(message).To(BeEmpty(), "unexpected oidc-message: %s", message)
		g.Expect(issuers).To(ConsistOf(want))
	}, 3*time.Minute, 10*time.Second).Should(Succeed())
}

func namespacePullRobotShortNameFromSecret(secret *corev1.Secret, testNamespace string) (string, error) {
	quayNamespace := "quay.io/" + quayOrgName() + "/" + testNamespace
	dockerConfig, err := buildutils.GetDockerConfigFromSecret(secret)
	if err != nil {
		return "", err
	}
	authEntry, ok := dockerConfig[quayNamespace]
	if !ok {
		return "", fmt.Errorf("docker config missing auth for %s", quayNamespace)
	}
	decodedBytes, err := base64.StdEncoding.DecodeString(authEntry.Auth)
	if err != nil {
		return "", err
	}
	user, _, _ := strings.Cut(string(decodedBytes), ":")
	shortName, found := strings.CutPrefix(user, quayOrgName()+"+")
	if !found {
		return "", fmt.Errorf("auth user %q is missing org prefix %s+", user, quayOrgName())
	}
	return shortName, nil
}

func getNamespacePullRobotShortName(f *framework.Framework, testNamespace string) string {
	secret, err := f.AsKubeAdmin.CommonController.GetSecret(testNamespace, constants.ComponentNamespacePullSecretName)
	Expect(err).ShouldNot(HaveOccurred())
	shortName, err := namespacePullRobotShortNameFromSecret(secret, testNamespace)
	Expect(err).ShouldNot(HaveOccurred())
	return shortName
}
