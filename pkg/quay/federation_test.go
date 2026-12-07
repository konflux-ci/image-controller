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

		err := client.ReplaceRobotFederation("org", robot, want)
		assert.NilError(t, err)
		assert.Assert(t, bytes.Contains(posted, []byte(`"audiences":["quay.example.com"]`)), "body: %s", posted)
		assert.Assert(t, !bytes.Contains(posted, []byte(`"id"`)), "new entry must omit id: %s", posted)
		assert.Assert(t, !bytes.Contains(posted, []byte("api_scopes")), "body: %s", posted)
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
