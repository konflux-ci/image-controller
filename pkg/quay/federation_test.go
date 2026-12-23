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
package quay

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"testing"

	"github.com/h2non/gock"
	"gotest.tools/v3/assert"
)

func TestQuayClient_RobotFederation(t *testing.T) {
	const robot = "k8f892bb4ea_69631aa9e7d29c9f2ca2"
	federationPath := "/organization/org/robots/" + robot + "/federation"

	t.Run("get returns audiences", func(t *testing.T) {
		defer gock.Off()
		client := federationTestClient(t)
		want := []RobotFederationConfig{{
			ID:        "fed-1",
			Issuer:    "https://oidc.example.com",
			Subject:   "system:serviceaccount:ns:build-pipeline-comp",
			Audiences: []string{"quay.example.com"},
		}}
		gock.New(testQuayApiUrl).
			Get(federationPath).
			Reply(http.StatusOK).
			JSON(want)

		got, err := client.GetRobotFederation("org", "org+"+robot)
		assert.NilError(t, err)
		assert.DeepEqual(t, got, want)
		assert.Assert(t, gock.IsDone())
	})

	t.Run("replace resends id and audiences and omits api_scopes", func(t *testing.T) {
		defer gock.Off()
		client := federationTestClient(t)
		gock.New(testQuayApiUrl).
			Get(federationPath).
			Reply(http.StatusOK).
			JSON([]RobotFederationConfig{{
				ID:        "fed-1",
				Issuer:    "https://oidc.example.com",
				Subject:   "system:serviceaccount:ns:build-pipeline-comp",
				Audiences: []string{"quay"},
			}})

		want := []RobotFederationConfig{{
			ID:        "fed-1",
			Issuer:    "https://oidc.example.com",
			Subject:   "system:serviceaccount:ns:build-pipeline-comp",
			Audiences: []string{"quay.example.com", "spoke.example.com"},
		}}
		var posted []byte
		gock.New(testQuayApiUrl).
			Post(federationPath).
			AddMatcher(func(req *http.Request, _ *gock.Request) (bool, error) {
				var err error
				posted, err = io.ReadAll(req.Body)
				if err != nil {
					return false, err
				}
				req.Body = io.NopCloser(bytes.NewReader(posted))
				return true, nil
			}).
			Reply(http.StatusOK).
			JSON(want)
		gock.New(testQuayApiUrl).
			Get(federationPath).
			Reply(http.StatusOK).
			JSON(want)

		err := client.ReplaceRobotFederation("org", robot, []RobotFederationConfig{{
			Issuer:    "https://oidc.example.com",
			Subject:   "system:serviceaccount:ns:build-pipeline-comp",
			Audiences: []string{"quay.example.com", "spoke.example.com"},
		}})
		assert.NilError(t, err)
		assert.Assert(t, !bytes.Contains(posted, []byte("api_scopes")), "posted body included api_scopes: %s", posted)

		var got []RobotFederationConfig
		assert.NilError(t, json.Unmarshal(posted, &got))
		assert.DeepEqual(t, got, want)
		assert.Assert(t, gock.IsDone())
	})

	t.Run("replace posts audiences when the robot has no federation yet", func(t *testing.T) {
		defer gock.Off()
		client := federationTestClient(t)
		gock.New(testQuayApiUrl).
			Get(federationPath).
			Reply(http.StatusNotFound).
			JSON(map[string]string{"detail": "Not Found"})

		want := []RobotFederationConfig{{
			Issuer:    "https://oidc.example.com",
			Subject:   "system:serviceaccount:ns:build-pipeline-comp",
			Audiences: []string{"quay.example.com"},
		}}
		var posted []byte
		gock.New(testQuayApiUrl).
			Post(federationPath).
			AddMatcher(func(req *http.Request, _ *gock.Request) (bool, error) {
				var err error
				posted, err = io.ReadAll(req.Body)
				if err != nil {
					return false, err
				}
				req.Body = io.NopCloser(bytes.NewReader(posted))
				return true, nil
			}).
			Reply(http.StatusOK).
			JSON(want)
		gock.New(testQuayApiUrl).
			Get(federationPath).
			Reply(http.StatusOK).
			JSON(want)

		err := client.ReplaceRobotFederation("org", robot, want)
		assert.NilError(t, err)
		assert.Assert(t, bytes.Contains(posted, []byte(`"audiences":["quay.example.com"]`)), "body: %s", posted)
		assert.Assert(t, !bytes.Contains(posted, []byte(`"id"`)), "new entry must omit id: %s", posted)
		assert.Assert(t, !bytes.Contains(posted, []byte("api_scopes")), "body: %s", posted)
		assert.Assert(t, gock.IsDone())
	})

	t.Run("does not leave a broader stored audience active", func(t *testing.T) {
		defer gock.Off()
		client := federationTestClient(t)
		broader := []RobotFederationConfig{{
			Issuer:    "https://oidc.example.com",
			Subject:   "sub",
			Audiences: []string{"quay", "broader"},
		}}
		requested := []RobotFederationConfig{{
			Issuer:    "https://oidc.example.com",
			Subject:   "sub",
			Audiences: []string{"quay"},
		}}
		gock.New(testQuayApiUrl).
			Get(federationPath).
			Reply(http.StatusOK).
			JSON(broader)
		gock.New(testQuayApiUrl).
			Post(federationPath).
			Reply(http.StatusOK).
			JSON(requested)
		gock.New(testQuayApiUrl).
			Get(federationPath).
			Reply(http.StatusOK).
			JSON(broader)
		gock.New(testQuayApiUrl).
			Delete(federationPath).
			Reply(http.StatusNoContent)

		err := client.ReplaceRobotFederation("org", robot, requested)
		assert.ErrorContains(t, err, "did not persist the requested audiences")
		assert.Assert(t, gock.IsDone())
	})

	t.Run("replace deletes the document when stored audiences do not match", func(t *testing.T) {
		defer gock.Off()
		client := federationTestClient(t)
		gock.New(testQuayApiUrl).
			Get(federationPath).
			Reply(http.StatusNotFound)
		want := []RobotFederationConfig{{
			Issuer:    "https://oidc.example.com",
			Subject:   "sub",
			Audiences: []string{"quay"},
		}}
		gock.New(testQuayApiUrl).
			Post(federationPath).
			Reply(http.StatusOK).
			JSON(want)
		gock.New(testQuayApiUrl).
			Get(federationPath).
			Reply(http.StatusOK).
			JSON([]RobotFederationConfig{{
				Issuer:    "https://oidc.example.com",
				Subject:   "sub",
				Audiences: []string{"quay", "broader"},
			}})
		gock.New(testQuayApiUrl).
			Delete(federationPath).
			Reply(http.StatusNoContent)

		err := client.ReplaceRobotFederation("org", robot, want)
		assert.ErrorContains(t, err, "did not persist the requested audiences")
		assert.Assert(t, gock.IsDone())
	})

	t.Run("replace deletes the document when stored api_scopes remain", func(t *testing.T) {
		defer gock.Off()
		client := federationTestClient(t)
		gock.New(testQuayApiUrl).
			Get(federationPath).
			Reply(http.StatusNotFound)
		want := []RobotFederationConfig{{
			Issuer:    "https://oidc.example.com",
			Subject:   "sub",
			Audiences: []string{"quay"},
		}}
		gock.New(testQuayApiUrl).
			Post(federationPath).
			Reply(http.StatusOK).
			JSON(want)
		gock.New(testQuayApiUrl).
			Get(federationPath).
			Reply(http.StatusOK).
			JSON([]RobotFederationConfig{{
				Issuer:    "https://oidc.example.com",
				Subject:   "sub",
				Audiences: []string{"quay"},
				APIScopes: []string{"org:admin"},
			}})
		gock.New(testQuayApiUrl).
			Delete(federationPath).
			Reply(http.StatusNoContent)

		err := client.ReplaceRobotFederation("org", robot, want)
		assert.ErrorContains(t, err, "did not persist the requested audiences")
		assert.Assert(t, gock.IsDone())
	})

	t.Run("delete federation", func(t *testing.T) {
		defer gock.Off()
		client := federationTestClient(t)
		gock.New(testQuayApiUrl).
			Delete(federationPath).
			Reply(http.StatusNoContent)

		err := client.DeleteRobotFederation("org", robot)
		assert.NilError(t, err)
		assert.Assert(t, gock.IsDone())
	})

	t.Run("delete is success when the document is already gone", func(t *testing.T) {
		defer gock.Off()
		client := federationTestClient(t)
		gock.New(testQuayApiUrl).
			Delete(federationPath).
			Reply(http.StatusNotFound)

		err := client.DeleteRobotFederation("org", robot)
		assert.NilError(t, err)
		assert.Assert(t, gock.IsDone())
	})

	t.Run("replace with an empty list deletes", func(t *testing.T) {
		defer gock.Off()
		client := federationTestClient(t)
		gock.New(testQuayApiUrl).
			Delete(federationPath).
			Reply(http.StatusNoContent)

		err := client.ReplaceRobotFederation("org", robot, nil)
		assert.NilError(t, err)
		assert.Assert(t, gock.IsDone())
	})

	t.Run("get missing federation is an empty list", func(t *testing.T) {
		defer gock.Off()
		client := federationTestClient(t)
		gock.New(testQuayApiUrl).
			Get(federationPath).
			Reply(http.StatusNotFound)

		got, err := client.GetRobotFederation("org", robot)
		assert.NilError(t, err)
		assert.Assert(t, len(got) == 0)
		assert.Assert(t, gock.IsDone())
	})
}

func federationTestClient(t *testing.T) *QuayClient {
	t.Helper()
	client := &http.Client{Transport: &http.Transport{}}
	gock.InterceptClient(client)
	return NewQuayClient(client, "authtoken", testQuayApiUrl)
}

func TestMergeFederationIDs(t *testing.T) {
	existing := []RobotFederationConfig{{
		ID:        "keep-me",
		Issuer:    "https://oidc.example.com",
		Subject:   "one",
		Audiences: []string{"old"},
	}}
	desired := []RobotFederationConfig{{
		Issuer:    "https://oidc.example.com",
		Subject:   "one",
		Audiences: []string{"new"},
	}, {
		Issuer:    "https://oidc.example.com",
		Subject:   "two",
		Audiences: []string{"new"},
	}}
	got := mergeFederationIDs(existing, desired)
	want := []RobotFederationConfig{{
		ID:        "keep-me",
		Issuer:    "https://oidc.example.com",
		Subject:   "one",
		Audiences: []string{"new"},
	}, {
		Issuer:    "https://oidc.example.com",
		Subject:   "two",
		Audiences: []string{"new"},
	}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("mergeFederationIDs() = %#v, want %#v", got, want)
	}
}

func TestReplaceRobotFederationValidation(t *testing.T) {
	client := federationTestClient(t)
	err := client.ReplaceRobotFederation("org", "robot", []RobotFederationConfig{{
		Issuer:    "",
		Subject:   "sub",
		Audiences: []string{"quay"},
	}})
	assert.ErrorContains(t, err, "missing issuer or subject")

	err = client.ReplaceRobotFederation("org", "robot", []RobotFederationConfig{{
		Issuer:    "https://oidc.example.com",
		Subject:   "sub",
		Audiences: nil,
	}})
	assert.ErrorContains(t, err, "missing audiences")
}

func TestRobotFederationInvalidRobotName(t *testing.T) {
	client := federationTestClient(t)
	_, err := client.GetRobotFederation("org", "BAD")
	assert.ErrorContains(t, err, "robot name is invalid")
	err = client.ReplaceRobotFederation("org", "BAD", []RobotFederationConfig{{
		Issuer:    "https://oidc.example.com",
		Subject:   "sub",
		Audiences: []string{"quay"},
	}})
	assert.ErrorContains(t, err, "robot name is invalid")
	err = client.DeleteRobotFederation("org", "BAD")
	assert.ErrorContains(t, err, "robot name is invalid")
}

func TestDecodeRobotFederation(t *testing.T) {
	got, err := decodeRobotFederation(&QuayResponse{body: nil, statusCode: http.StatusOK})
	assert.NilError(t, err)
	assert.DeepEqual(t, got, []RobotFederationConfig{})

	got, err = decodeRobotFederation(&QuayResponse{body: []byte("null"), statusCode: http.StatusOK})
	assert.NilError(t, err)
	assert.DeepEqual(t, got, []RobotFederationConfig{})

	got, err = decodeRobotFederation(&QuayResponse{body: []byte("[]"), statusCode: http.StatusOK})
	assert.NilError(t, err)
	assert.DeepEqual(t, got, []RobotFederationConfig{})

	want := []RobotFederationConfig{{
		ID:        "1",
		Issuer:    "https://oidc.example.com",
		Subject:   "sub",
		Audiences: []string{"quay"},
	}}
	body, err := json.Marshal(map[string]any{"federation_config": want})
	assert.NilError(t, err)
	got, err = decodeRobotFederation(&QuayResponse{body: body, statusCode: http.StatusOK})
	assert.NilError(t, err)
	assert.DeepEqual(t, got, want)

	got, err = decodeRobotFederation(&QuayResponse{body: []byte(`{"federation_config":null}`), statusCode: http.StatusOK})
	assert.NilError(t, err)
	assert.DeepEqual(t, got, []RobotFederationConfig{})

	_, err = decodeRobotFederation(&QuayResponse{body: []byte("{bad"), statusCode: http.StatusOK})
	assert.ErrorContains(t, err, "failed to unmarshal robot federation")
}

func TestFederationStatusError(t *testing.T) {
	err := federationStatusError("get robot federation", "robot", &QuayResponse{
		body:       []byte(`{"error_message":"boom"}`),
		statusCode: http.StatusBadRequest,
	})
	assert.ErrorContains(t, err, "boom")
	assert.ErrorContains(t, err, "Status code: 400")

	err = federationStatusError("get robot federation", "robot", &QuayResponse{
		body:       []byte(`{"error":"err-field"}`),
		statusCode: http.StatusForbidden,
	})
	assert.ErrorContains(t, err, "err-field")

	err = federationStatusError("get robot federation", "robot", &QuayResponse{
		body:       []byte(`{"message":"msg-field"}`),
		statusCode: http.StatusInternalServerError,
	})
	assert.ErrorContains(t, err, "msg-field")

	err = federationStatusError("get robot federation", "robot", &QuayResponse{
		body:       []byte(`not-json`),
		statusCode: http.StatusBadGateway,
	})
	assert.ErrorContains(t, err, "get robot federation")
}

func TestQuayClient_RobotFederationErrorResponses(t *testing.T) {
	const robot = "k8f892bb4ea_69631aa9e7d29c9f2ca2"
	federationPath := "/organization/org/robots/" + robot + "/federation"

	t.Run("get non-404 error", func(t *testing.T) {
		defer gock.Off()
		client := federationTestClient(t)
		gock.New(testQuayApiUrl).
			Get(federationPath).
			Reply(http.StatusBadRequest).
			JSON(map[string]string{"error_message": "bad get"})
		_, err := client.GetRobotFederation("org", robot)
		assert.ErrorContains(t, err, "bad get")
	})

	t.Run("replace non-success error", func(t *testing.T) {
		defer gock.Off()
		client := federationTestClient(t)
		gock.New(testQuayApiUrl).
			Get(federationPath).
			Reply(http.StatusNotFound)
		gock.New(testQuayApiUrl).
			Post(federationPath).
			Reply(http.StatusBadRequest).
			JSON(map[string]string{"error": "bad replace"})
		err := client.ReplaceRobotFederation("org", robot, []RobotFederationConfig{{
			Issuer:    "https://oidc.example.com",
			Subject:   "sub",
			Audiences: []string{"quay"},
		}})
		assert.ErrorContains(t, err, "bad replace")
	})

	t.Run("delete non-success error", func(t *testing.T) {
		defer gock.Off()
		client := federationTestClient(t)
		gock.New(testQuayApiUrl).
			Delete(federationPath).
			Reply(http.StatusBadRequest).
			JSON(map[string]string{"message": "bad delete"})
		err := client.DeleteRobotFederation("org", robot)
		assert.ErrorContains(t, err, "bad delete")
	})

	t.Run("get wrapped federation_config body", func(t *testing.T) {
		defer gock.Off()
		client := federationTestClient(t)
		want := []RobotFederationConfig{{
			Issuer:    "https://oidc.example.com",
			Subject:   "sub",
			Audiences: []string{"quay"},
		}}
		gock.New(testQuayApiUrl).
			Get(federationPath).
			Reply(http.StatusOK).
			JSON(map[string]any{"federation_config": want})
		got, err := client.GetRobotFederation("org", robot)
		assert.NilError(t, err)
		assert.DeepEqual(t, got, want)
	})
}
