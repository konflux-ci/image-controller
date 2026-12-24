/*
Copyright 2023 Red Hat, Inc.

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
	"strings"
	"testing"

	irv1alpha1 "github.com/konflux-ci/image-controller/api/konflux/v1alpha1"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestGenerateQuayRobotAccountName(t *testing.T) {
	longRandomString := getRandomString(300)
	expectedRobotAccountLongPrefix := longRandomString[0:220]

	testCases := []struct {
		name                           string
		imageRepositoryName            string
		isPull                         bool
		expectedRobotAccountNamePrefix string
	}{
		{
			name:                           "Should generate push Quay robot account name",
			imageRepositoryName:            "my-image/some.name",
			isPull:                         false,
			expectedRobotAccountNamePrefix: "my_image_some_name",
		},
		{
			name:                           "Should limit length of push Quay robot account name",
			imageRepositoryName:            longRandomString,
			isPull:                         false,
			expectedRobotAccountNamePrefix: expectedRobotAccountLongPrefix,
		},
		{
			name:                           "Should generate pull Quay robot account name",
			imageRepositoryName:            "my-image/some.name",
			isPull:                         true,
			expectedRobotAccountNamePrefix: "my_image_some_name",
		},
		{
			name:                           "Should limit length of pull Quay robot account name",
			imageRepositoryName:            longRandomString,
			isPull:                         true,
			expectedRobotAccountNamePrefix: expectedRobotAccountLongPrefix,
		},
		{
			name:                           "Should prevent multiple underscores in Quay robot account name",
			imageRepositoryName:            "my__app_tenant_component____name",
			isPull:                         false,
			expectedRobotAccountNamePrefix: "my_app_tenant_component_name",
		},
		{
			name:                           "Should prevent multiple underscores in Quay robot account name cause be other symbols replacement",
			imageRepositoryName:            "my_._image_/_repository_-_name_",
			isPull:                         true,
			expectedRobotAccountNamePrefix: "my_image_repository_name",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			robotAccountName := generateQuayRobotAccountName(tc.imageRepositoryName, tc.isPull)

			if len(robotAccountName) > 253 {
				t.Error("robot account name is longer than allowed")
			}
			if !strings.HasPrefix(robotAccountName, tc.expectedRobotAccountNamePrefix+"_") {
				t.Errorf("Expected to have %s prefix in robot account %s", tc.expectedRobotAccountNamePrefix, robotAccountName)
			}
			if tc.isPull {
				if !strings.HasSuffix(robotAccountName, "_pull") {
					t.Error("Expecting '_pull' suffix for pull robot account name")
				}
			}
		})
	}
}

func TestRemoveDuplicateUnderscores(t *testing.T) {
	testCases := []struct {
		name     string
		arg      string
		expected string
	}{
		{
			name:     "Should not modify string without repeating underscores",
			arg:      "my_test_string",
			expected: "my_test_string",
		},
		{
			name:     "Should handle double underscores",
			arg:      "my_test__string",
			expected: "my_test_string",
		},
		{
			name:     "Should handle multiple underscores",
			arg:      "my_test____________string",
			expected: "my_test_string",
		},
		{
			name:     "Should handle underscores in many places",
			arg:      "my____test__string",
			expected: "my_test_string",
		},
		{
			name:     "Should handle underscores at the beginning and end",
			arg:      "__my_test__string__",
			expected: "_my_test_string_",
		},
		{
			name:     "Should handle empty string",
			arg:      "",
			expected: "",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got := removeDuplicateUnderscores(tc.arg)

			if got != tc.expected {
				t.Errorf("Expected %s, but got %s", tc.expected, got)
			}
		})
	}
}

func TestGetSecretName(t *testing.T) {
	longImageRepositoryCrName := getRandomString(300)
	expectedSecretLongPrefix := longImageRepositoryCrName[0:220]

	testCases := []struct {
		name                  string
		imageRepositoryCrName string
		IsPullOnly            bool
		isOldGroup            bool
		expectedSecretName    string
	}{
		{
			name:                  "Should generate push secret name",
			imageRepositoryCrName: "my-image-repo",
			IsPullOnly:            false,
			isOldGroup:            false,
			expectedSecretName:    "my-image-repo-img-push",
		},
		{
			name:                  "Should generate push secret name if component name is too long",
			imageRepositoryCrName: longImageRepositoryCrName,
			IsPullOnly:            false,
			isOldGroup:            false,
			expectedSecretName:    expectedSecretLongPrefix + "-img-push",
		},
		{
			name:                  "Should generate pull secret name",
			imageRepositoryCrName: "my-image-repo",
			IsPullOnly:            true,
			isOldGroup:            false,
			expectedSecretName:    "my-image-repo-img-pull",
		},
		{
			name:                  "Should generate pull secret name if component name is too long",
			imageRepositoryCrName: longImageRepositoryCrName,
			IsPullOnly:            true,
			isOldGroup:            false,
			expectedSecretName:    expectedSecretLongPrefix + "-img-pull",
		},
		// remove after fully migrated to new group - start
		{
			name:                  "Should generate old group push secret name",
			imageRepositoryCrName: "my-image-repo",
			IsPullOnly:            false,
			isOldGroup:            true,
			expectedSecretName:    "my-image-repo-image-push",
		},
		{
			name:                  "Should generate old group push secret name if component name is too long",
			imageRepositoryCrName: longImageRepositoryCrName,
			IsPullOnly:            false,
			isOldGroup:            true,
			expectedSecretName:    expectedSecretLongPrefix + "-image-push",
		},
		{
			name:                  "Should generate old group pull secret name",
			imageRepositoryCrName: "my-image-repo",
			IsPullOnly:            true,
			isOldGroup:            true,
			expectedSecretName:    "my-image-repo-image-pull",
		},
		{
			name:                  "Should generate old group pull secret name if component name is too long",
			imageRepositoryCrName: longImageRepositoryCrName,
			IsPullOnly:            true,
			isOldGroup:            true,
			expectedSecretName:    expectedSecretLongPrefix + "-image-pull",
		},
		// remove after fully migrated to new group - end
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			imageRepository := &irv1alpha1.ImageRepository{
				ObjectMeta: v1.ObjectMeta{
					Name: tc.imageRepositoryCrName,
				},
			}

			secretName := getSecretName(imageRepository, tc.IsPullOnly, tc.isOldGroup)

			if len(secretName) > 253 {
				t.Error("secret name is longer than allowed")
			}
			if secretName != tc.expectedSecretName {
				t.Errorf("Expected secret name %s, but got %s", tc.expectedSecretName, secretName)
			}
		})
	}
}

func TestIsComponentLinked(t *testing.T) {
	testCases := []struct {
		name            string
		imageRepository *irv1alpha1.ImageRepository
		expect          bool
	}{
		{
			name: "Should recognize linked component",
			imageRepository: &irv1alpha1.ImageRepository{
				ObjectMeta: v1.ObjectMeta{
					Labels: map[string]string{
						ApplicationNameLabelName: "application-name",
						ComponentNameLabelName:   "component-name",
					},
				},
			},
			expect: true,
		},
		{
			name:            "Should not be linked to component if labels missing",
			imageRepository: &irv1alpha1.ImageRepository{},
			expect:          false,
		},
		{
			name: "Should be linked to component even if application label missing",
			imageRepository: &irv1alpha1.ImageRepository{
				ObjectMeta: v1.ObjectMeta{
					Labels: map[string]string{
						ComponentNameLabelName: "component-name",
					},
				},
			},
			expect: true,
		},
		{
			name: "Should not be linked to component if component label missing",
			imageRepository: &irv1alpha1.ImageRepository{
				ObjectMeta: v1.ObjectMeta{
					Labels: map[string]string{
						ApplicationNameLabelName: "application-name",
					},
				},
			},
			expect: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got := isComponentLinked(tc.imageRepository, false)

			if got != tc.expect {
				t.Errorf("isComponentLinked() for %v: expected %t but got %t", tc.imageRepository, tc.expect, got)
			}
		})
	}
}

// remove after fully migrated to new group
func TestIsComponentLinkedOldModel(t *testing.T) {
	testCases := []struct {
		name            string
		imageRepository *irv1alpha1.ImageRepository
		expect          bool
	}{
		{
			name: "Should recognize linked component",
			imageRepository: &irv1alpha1.ImageRepository{
				ObjectMeta: v1.ObjectMeta{
					Labels: map[string]string{
						ApplicationNameLabelName:       "application-name",
						ComponentNameLabelNameOldModel: "component-name",
					},
				},
			},
			expect: true,
		},
		{
			name:            "Should not be linked to component if labels missing",
			imageRepository: &irv1alpha1.ImageRepository{},
			expect:          false,
		},
		{
			name: "Should be linked to component even if application label missing",
			imageRepository: &irv1alpha1.ImageRepository{
				ObjectMeta: v1.ObjectMeta{
					Labels: map[string]string{
						ComponentNameLabelNameOldModel: "component-name",
					},
				},
			},
			expect: true,
		},
		{
			name: "Should not be linked to component if component label missing",
			imageRepository: &irv1alpha1.ImageRepository{
				ObjectMeta: v1.ObjectMeta{
					Labels: map[string]string{
						ApplicationNameLabelName: "application-name",
					},
				},
			},
			expect: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got := isComponentLinked(tc.imageRepository, true)

			if got != tc.expect {
				t.Errorf("isComponentLinked() for %v: expected %t but got %t", tc.imageRepository, tc.expect, got)
			}
		})
	}
}

func TestGetQuayImageNameAndURL(t *testing.T) {
	type imageRepositoryConfig struct {
		SpecName          string
		StatusImageUrl    string
		IsComponentLinked bool
	}
	const crName = "my-image"
	const namespace = "my-namespace"
	const componentName = "my-component"
	getTestImageRepo := func(config imageRepositoryConfig) *irv1alpha1.ImageRepository {
		imageRepo := &irv1alpha1.ImageRepository{
			ObjectMeta: v1.ObjectMeta{
				Name:      crName,
				Namespace: namespace,
			},
			Spec: irv1alpha1.ImageRepositorySpec{
				Image: irv1alpha1.ImageParameters{
					Name: config.SpecName,
				},
			},
			Status: irv1alpha1.ImageRepositoryStatus{
				Image: irv1alpha1.ImageStatus{
					URL: config.StatusImageUrl,
				},
			},
		}
		if config.IsComponentLinked {
			imageRepo.ObjectMeta.Labels = map[string]string{
				ComponentNameLabelName: componentName,
			}
		}
		return imageRepo
	}

	r := ImageRepositoryReconciler{
		QuayHost:                   "registry.org",
		QuayOrganization:           "my-org",
		IsOldGroup:                 false,
		QuayImageDefaultVisibility: "public",
	}

	testCases := []struct {
		name              string
		imageRepoConfig   imageRepositoryConfig
		expectedImageName string
		// expectedImageUrl is always registry.domain/org/ + expectedImageName, so calculate it in the test
	}{
		{
			name:              "Should generate default image name based on ImageRepository object name",
			imageRepoConfig:   imageRepositoryConfig{},
			expectedImageName: fmt.Sprintf("%s/%s", namespace, crName),
		},
		{
			name:              "Should generate default image name based on ImageRepository object name and Component name",
			imageRepoConfig:   imageRepositoryConfig{IsComponentLinked: true},
			expectedImageName: fmt.Sprintf("%s/%s", namespace, componentName),
		},
		{
			name:              "Should generate image name based on name in spec, name doesn't include namespace",
			imageRepoConfig:   imageRepositoryConfig{SpecName: "custom-name"},
			expectedImageName: fmt.Sprintf("%s/custom-name", namespace),
		},
		{
			name:              "Should generate image name based on name in spec, name includes namespace",
			imageRepoConfig:   imageRepositoryConfig{SpecName: fmt.Sprintf("%s/custom-name", namespace)},
			expectedImageName: fmt.Sprintf("%s/custom-name", namespace),
		},
		{
			name:              "Should generate image name based on name in spec, name has slash prefix",
			imageRepoConfig:   imageRepositoryConfig{SpecName: "/custom/name"},
			expectedImageName: fmt.Sprintf("%s/custom/name", namespace),
		},
		{
			name: "Should get image name from image url in status",
			imageRepoConfig: imageRepositoryConfig{
				SpecName:       "name-in-spec",
				StatusImageUrl: fmt.Sprintf("%s/%s/%s/name-in-status", r.QuayHost, r.QuayOrganization, namespace),
			},
			expectedImageName: fmt.Sprintf("%s/name-in-status", namespace),
		},
		{
			name: "Should ignore image url in status if it attempts to reference another namespace (tenant)",
			imageRepoConfig: imageRepositoryConfig{
				SpecName:       "name-in-spec",
				StatusImageUrl: fmt.Sprintf("%s/%s/not-owned-namespace/name-in-status", r.QuayHost, r.QuayOrganization),
			},
			expectedImageName: fmt.Sprintf("%s/name-in-spec", namespace),
		},
		{
			name: "Should ignore image url in status if it attempts to reference another organization",
			imageRepoConfig: imageRepositoryConfig{
				SpecName:       "name-in-spec",
				StatusImageUrl: fmt.Sprintf("%s/not-owned-org/%s/name-in-status", r.QuayHost, namespace),
			},
			expectedImageName: fmt.Sprintf("%s/name-in-spec", namespace),
		},
		{
			name: "Should ignore image url in status if it attempts to reference another registry",
			imageRepoConfig: imageRepositoryConfig{
				SpecName:       "name-in-spec",
				StatusImageUrl: fmt.Sprintf("another-registry.io/%s/%s/name-in-status", r.QuayOrganization, namespace),
			},
			expectedImageName: fmt.Sprintf("%s/name-in-spec", namespace),
		},
		{
			name: "Should ignore name in spec if it was changed and status has correct image url",
			imageRepoConfig: imageRepositoryConfig{
				SpecName:       "new-name",
				StatusImageUrl: fmt.Sprintf("%s/%s/%s/name-at-creation", r.QuayHost, r.QuayOrganization, namespace),
			},
			expectedImageName: fmt.Sprintf("%s/name-at-creation", namespace),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			imageRepository := getTestImageRepo(tc.imageRepoConfig)

			imageName, imageUrl := r.getQuayImageNameAndURL(imageRepository, r.IsOldGroup)

			if imageName != tc.expectedImageName {
				t.Errorf("getQuayImageNameAndURL() got %s image name, but expected %s", imageName, tc.expectedImageName)
			}
			expectedImageUrl := fmt.Sprintf("%s/%s/%s", r.QuayHost, r.QuayOrganization, imageName)
			if imageUrl != expectedImageUrl {
				t.Errorf("getQuayImageNameAndURL() got %s image url, but expected %s", imageUrl, expectedImageUrl)
			}
		})
	}
}

// remove after fully migrated to new group
func TestGetQuayImageNameAndURLOldModel(t *testing.T) {
	type imageRepositoryConfig struct {
		SpecName          string
		StatusImageUrl    string
		IsComponentLinked bool
	}
	const crName = "my-image"
	const namespace = "my-namespace"
	const componentName = "my-component"
	getTestImageRepo := func(config imageRepositoryConfig) *irv1alpha1.ImageRepository {
		imageRepo := &irv1alpha1.ImageRepository{
			ObjectMeta: v1.ObjectMeta{
				Name:      crName,
				Namespace: namespace,
			},
			Spec: irv1alpha1.ImageRepositorySpec{
				Image: irv1alpha1.ImageParameters{
					Name: config.SpecName,
				},
			},
			Status: irv1alpha1.ImageRepositoryStatus{
				Image: irv1alpha1.ImageStatus{
					URL: config.StatusImageUrl,
				},
			},
		}
		if config.IsComponentLinked {
			imageRepo.ObjectMeta.Labels = map[string]string{
				ComponentNameLabelNameOldModel: componentName,
			}
		}
		return imageRepo
	}

	r := ImageRepositoryReconciler{
		QuayHost:                   "registry.org",
		QuayOrganization:           "my-org",
		IsOldGroup:                 true,
		QuayImageDefaultVisibility: "public",
	}

	testCases := []struct {
		name              string
		imageRepoConfig   imageRepositoryConfig
		expectedImageName string
		// expectedImageUrl is always registry.domain/org/ + expectedImageName, so calculate it in the test
	}{
		{
			name:              "Should generate default image name based on ImageRepository object name",
			imageRepoConfig:   imageRepositoryConfig{},
			expectedImageName: fmt.Sprintf("%s/%s", namespace, crName),
		},
		{
			name:              "Should generate default image name based on ImageRepository object name and Component name",
			imageRepoConfig:   imageRepositoryConfig{IsComponentLinked: true},
			expectedImageName: fmt.Sprintf("%s/%s", namespace, componentName),
		},
		{
			name:              "Should generate image name based on name in spec, name doesn't include namespace",
			imageRepoConfig:   imageRepositoryConfig{SpecName: "custom-name"},
			expectedImageName: fmt.Sprintf("%s/custom-name", namespace),
		},
		{
			name:              "Should generate image name based on name in spec, name includes namespace",
			imageRepoConfig:   imageRepositoryConfig{SpecName: fmt.Sprintf("%s/custom-name", namespace)},
			expectedImageName: fmt.Sprintf("%s/custom-name", namespace),
		},
		{
			name:              "Should generate image name based on name in spec, name has slash prefix",
			imageRepoConfig:   imageRepositoryConfig{SpecName: "/custom/name"},
			expectedImageName: fmt.Sprintf("%s/custom/name", namespace),
		},
		{
			name: "Should get image name from image url in status",
			imageRepoConfig: imageRepositoryConfig{
				SpecName:       "name-in-spec",
				StatusImageUrl: fmt.Sprintf("%s/%s/%s/name-in-status", r.QuayHost, r.QuayOrganization, namespace),
			},
			expectedImageName: fmt.Sprintf("%s/name-in-status", namespace),
		},
		{
			name: "Should ignore image url in status if it attempts to reference another namespace (tenant)",
			imageRepoConfig: imageRepositoryConfig{
				SpecName:       "name-in-spec",
				StatusImageUrl: fmt.Sprintf("%s/%s/not-owned-namespace/name-in-status", r.QuayHost, r.QuayOrganization),
			},
			expectedImageName: fmt.Sprintf("%s/name-in-spec", namespace),
		},
		{
			name: "Should ignore image url in status if it attempts to reference another organization",
			imageRepoConfig: imageRepositoryConfig{
				SpecName:       "name-in-spec",
				StatusImageUrl: fmt.Sprintf("%s/not-owned-org/%s/name-in-status", r.QuayHost, namespace),
			},
			expectedImageName: fmt.Sprintf("%s/name-in-spec", namespace),
		},
		{
			name: "Should ignore image url in status if it attempts to reference another registry",
			imageRepoConfig: imageRepositoryConfig{
				SpecName:       "name-in-spec",
				StatusImageUrl: fmt.Sprintf("another-registry.io/%s/%s/name-in-status", r.QuayOrganization, namespace),
			},
			expectedImageName: fmt.Sprintf("%s/name-in-spec", namespace),
		},
		{
			name: "Should ignore name in spec if it was changed and status has correct image url",
			imageRepoConfig: imageRepositoryConfig{
				SpecName:       "new-name",
				StatusImageUrl: fmt.Sprintf("%s/%s/%s/name-at-creation", r.QuayHost, r.QuayOrganization, namespace),
			},
			expectedImageName: fmt.Sprintf("%s/name-at-creation", namespace),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			imageRepository := getTestImageRepo(tc.imageRepoConfig)

			imageName, imageUrl := r.getQuayImageNameAndURL(imageRepository, r.IsOldGroup)

			if imageName != tc.expectedImageName {
				t.Errorf("getQuayImageNameAndURL() got %s image name, but expected %s", imageName, tc.expectedImageName)
			}
			expectedImageUrl := fmt.Sprintf("%s/%s/%s", r.QuayHost, r.QuayOrganization, imageName)
			if imageUrl != expectedImageUrl {
				t.Errorf("getQuayImageNameAndURL() got %s image url, but expected %s", imageUrl, expectedImageUrl)
			}
		})
	}
}

func TestApplyDefaultImageVisibility(t *testing.T) {
	testCases := []struct {
		name                 string
		configuredVisibility string
		specVisibility       irv1alpha1.ImageVisibility
		expectedVisibility   irv1alpha1.ImageVisibility
	}{
		{
			name:                 "Should apply public when configured with public",
			configuredVisibility: "public",
			expectedVisibility:   irv1alpha1.ImageVisibilityPublic,
		},
		{
			name:                 "Should apply private when configured with private",
			configuredVisibility: "private",
			expectedVisibility:   irv1alpha1.ImageVisibilityPrivate,
		},
		{
			name:               "should apply public when visibility is not set",
			expectedVisibility: irv1alpha1.ImageVisibilityPublic,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			reconciler := ImageRepositoryReconciler{
				QuayImageDefaultVisibility: tc.configuredVisibility,
			}

			imageRepo := &irv1alpha1.ImageRepository{
				Spec: irv1alpha1.ImageRepositorySpec{
					Image: irv1alpha1.ImageParameters{
						Visibility: tc.specVisibility,
					},
				},
			}

			reconciler.applyDefaultImageVisibility(imageRepo)

			if imageRepo.Spec.Image.Visibility != tc.expectedVisibility {
				t.Errorf("Expected visibility %s, but got %s", tc.expectedVisibility, imageRepo.Spec.Image.Visibility)
			}
		})
	}
}

func TestGetQuayImageNameAndURLUsesRecordedPathWhenStatusIsEmpty(t *testing.T) {
	r := ImageRepositoryReconciler{
		QuayHost:         "registry.org",
		QuayOrganization: "my-org",
	}
	repo := &irv1alpha1.ImageRepository{
		ObjectMeta: v1.ObjectMeta{
			Name:      "my-image",
			Namespace: "my-namespace",
			Annotations: map[string]string{
				provisionedRepositoryAnnotation: "my-namespace/name-at-creation",
			},
		},
		Spec: irv1alpha1.ImageRepositorySpec{
			Image: irv1alpha1.ImageParameters{Name: "my-namespace/edited"},
		},
	}
	name, _ := r.getQuayImageNameAndURL(repo, false)
	if name != "my-namespace/name-at-creation" {
		t.Fatalf("name = %s", name)
	}

	repo.Annotations[provisionedRepositoryAnnotation] = "other-namespace/name"
	name, _ = r.getQuayImageNameAndURL(repo, false)
	if name != "my-namespace/edited" {
		t.Fatalf("foreign annotation used: %s", name)
	}

	repo.Annotations[provisionedRepositoryAnnotation] = "my-namespace/name-at-creation"
	repo.Status.Image.URL = "registry.org/my-org/my-namespace/from-status"
	name, _ = r.getQuayImageNameAndURL(repo, false)
	if name != "my-namespace/from-status" {
		t.Fatalf("status did not win: %s", name)
	}

	old := repo.DeepCopy()
	old.Annotations = map[string]string{
		provisionedRepositoryAnnotationOldModel: "my-namespace/old-path",
	}
	old.Status.Image.URL = ""
	old.Spec.Image.Name = "my-namespace/edited"
	name, _ = r.getQuayImageNameAndURL(old, true)
	if name != "my-namespace/old-path" {
		t.Fatalf("old annotation name = %s", name)
	}
}

func TestEnsureProvisionedRepositoryAnnotation(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := irv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	repo := &irv1alpha1.ImageRepository{
		ObjectMeta: v1.ObjectMeta{Name: "my-image", Namespace: "my-namespace"},
		Status: irv1alpha1.ImageRepositoryStatus{
			Image: irv1alpha1.ImageStatus{URL: "registry.org/my-org/my-namespace/original"},
		},
		Spec: irv1alpha1.ImageRepositorySpec{
			Image: irv1alpha1.ImageParameters{Name: "my-namespace/edited"},
		},
	}
	r := ImageRepositoryReconciler{
		Client:           fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(repo).WithObjects(repo).Build(),
		QuayHost:         "registry.org",
		QuayOrganization: "my-org",
	}
	if err := r.ensureProvisionedRepositoryAnnotation(context.Background(), repo, "my-namespace/original"); err != nil {
		t.Fatal(err)
	}
	if repo.Annotations[provisionedRepositoryAnnotation] != "my-namespace/original" {
		t.Fatalf("annotation = %v", repo.Annotations)
	}
	repo.Spec.Image.Name = "my-namespace/changed-again"
	if err := r.ensureProvisionedRepositoryAnnotation(context.Background(), repo, "my-namespace/original"); err != nil {
		t.Fatal(err)
	}
	if repo.Annotations[provisionedRepositoryAnnotation] != "my-namespace/original" {
		t.Fatalf("annotation was replaced: %v", repo.Annotations)
	}

	wiped := repo.DeepCopy()
	wiped.Name = "wiped"
	wiped.Annotations = nil
	wiped.Status.Image.URL = ""
	wiped.ResourceVersion = ""
	if err := r.Client.Create(context.Background(), wiped); err != nil {
		t.Fatal(err)
	}
	if err := r.ensureProvisionedRepositoryAnnotation(context.Background(), wiped, "my-namespace/edited"); err != nil {
		t.Fatal(err)
	}
	if wiped.Annotations[provisionedRepositoryAnnotation] != "" {
		t.Fatalf("spec path was recorded: %v", wiped.Annotations)
	}
}

func TestGetQuayImageNameAndURLRejectsDotSegments(t *testing.T) {
	r := ImageRepositoryReconciler{
		QuayHost:         "registry.org",
		QuayOrganization: "my-org",
	}
	testCases := []struct {
		name       string
		statusURL  string
		annotation string
		specName   string
		want       string
	}{
		{
			name:      "status dot segments fall through to spec",
			statusURL: "registry.org/my-org/my-namespace/../../other-namespace/repo",
			specName:  "my-namespace/comp",
			want:      "my-namespace/comp",
		},
		{
			name:       "encoded annotation is ignored",
			annotation: "my-namespace/%2e%2e/%2e%2e/other-namespace/repo",
			specName:   "my-namespace/comp",
			want:       "my-namespace/comp",
		},
		{
			name:       "uppercase encoded dot segment is ignored",
			annotation: "my-namespace/%2E%2E/other-namespace/repo",
			specName:   "my-namespace/comp",
			want:       "my-namespace/comp",
		},
		{
			name:       "double encoded dot segment is ignored",
			annotation: "my-namespace/%252e%252e/other-namespace/repo",
			specName:   "my-namespace/comp",
			want:       "my-namespace/comp",
		},
		{
			name:     "spec dot segments fall back to the object name",
			specName: "my-namespace/../../other-namespace/repo",
			want:     "my-namespace/my-image",
		},
		{
			name:      "embedded dots are one segment",
			statusURL: "registry.org/my-org/my-namespace/b..c",
			want:      "my-namespace/b..c",
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			repo := &irv1alpha1.ImageRepository{
				ObjectMeta: v1.ObjectMeta{Name: "my-image", Namespace: "my-namespace"},
				Spec: irv1alpha1.ImageRepositorySpec{
					Image: irv1alpha1.ImageParameters{Name: tc.specName},
				},
			}
			if tc.annotation != "" {
				repo.Annotations = map[string]string{provisionedRepositoryAnnotation: tc.annotation}
			}
			repo.Status.Image.URL = tc.statusURL
			got, _ := r.getQuayImageNameAndURL(repo, false)
			if got != tc.want {
				t.Fatalf("name = %s, want %s", got, tc.want)
			}
			if strings.Contains(got, "/../") || strings.Contains(got, "%2e") || strings.Contains(got, "%2E") {
				t.Fatalf("unsafe path returned: %s", got)
			}
		})
	}
}

func TestEnsureProvisionedRepositoryAnnotationRecordsDotNameOnce(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := irv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	repo := &irv1alpha1.ImageRepository{
		ObjectMeta: v1.ObjectMeta{Name: "my-image", Namespace: "my-namespace"},
		Spec: irv1alpha1.ImageRepositorySpec{
			Image: irv1alpha1.ImageParameters{Name: "my-namespace/comp"},
		},
		Status: irv1alpha1.ImageRepositoryStatus{
			Image: irv1alpha1.ImageStatus{URL: "registry.org/my-org/my-namespace/b..c"},
		},
	}
	updates := 0
	r := ImageRepositoryReconciler{
		Client: fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(repo).
			WithObjects(repo).
			WithInterceptorFuncs(interceptor.Funcs{
				Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					updates++
					return c.Update(ctx, obj, opts...)
				},
			}).
			Build(),
		QuayHost:         "registry.org",
		QuayOrganization: "my-org",
	}
	name, _ := r.getQuayImageNameAndURL(repo, false)
	if err := r.ensureProvisionedRepositoryAnnotation(context.Background(), repo, name); err != nil {
		t.Fatal(err)
	}
	if err := r.ensureProvisionedRepositoryAnnotation(context.Background(), repo, name); err != nil {
		t.Fatal(err)
	}
	if repo.Annotations[provisionedRepositoryAnnotation] != "my-namespace/b..c" {
		t.Fatalf("annotation = %v", repo.Annotations)
	}
	if updates != 1 {
		t.Fatalf("updates = %d", updates)
	}

	unsafe := repo.DeepCopy()
	unsafe.Name = "unsafe"
	unsafe.ResourceVersion = ""
	unsafe.Annotations = nil
	unsafe.Status.Image.URL = "registry.org/my-org/my-namespace/../../other-namespace/repo"
	if err := r.Client.Create(context.Background(), unsafe); err != nil {
		t.Fatal(err)
	}
	before := updates
	resolved, _ := r.getQuayImageNameAndURL(unsafe, false)
	if err := r.ensureProvisionedRepositoryAnnotation(context.Background(), unsafe, resolved); err != nil {
		t.Fatal(err)
	}
	if unsafe.Annotations[provisionedRepositoryAnnotation] != "" {
		t.Fatalf("dot-segment status was recorded: %v", unsafe.Annotations)
	}
	if updates != before {
		t.Fatalf("invalid status caused an update, updates=%d", updates)
	}
}
