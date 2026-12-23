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
	"fmt"
	"net/http"
)

func (c *QuayClient) robotFederationURL(organization, robotName string) (string, error) {
	shortName, err := handleRobotName(robotName)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s/organization/%s/robots/%s/federation", c.url, organization, shortName), nil
}

// GetRobotFederation reads the federation document for a robot.
// Quay returns a JSON array. A 404 means the robot has no federation document.
func (c *QuayClient) GetRobotFederation(organization, robotName string) ([]RobotFederationConfig, error) {
	url, err := c.robotFederationURL(organization, robotName)
	if err != nil {
		return nil, err
	}
	resp, err := c.doRequest(url, http.MethodGet, nil)
	if err != nil {
		return nil, err
	}
	if resp.GetStatusCode() == http.StatusNotFound {
		return []RobotFederationConfig{}, nil
	}
	if resp.GetStatusCode() != http.StatusOK {
		return nil, federationStatusError("get robot federation", robotName, resp)
	}
	return decodeRobotFederation(resp)
}

// ReplaceRobotFederation replaces the whole federation list.
// An empty list deletes the document. Otherwise the current list is read and
// each desired subject that already exists is resent with its id.
func (c *QuayClient) ReplaceRobotFederation(organization, robotName string, entries []RobotFederationConfig) error {
	if len(entries) == 0 {
		return c.DeleteRobotFederation(organization, robotName)
	}
	for i := range entries {
		if entries[i].Issuer == "" || entries[i].Subject == "" {
			return fmt.Errorf("federation entry is missing issuer or subject")
		}
		if len(entries[i].Audiences) == 0 {
			return fmt.Errorf("federation entry for issuer %s subject %s is missing audiences", entries[i].Issuer, entries[i].Subject)
		}
	}

	shortName, err := handleRobotName(robotName)
	if err != nil {
		return err
	}
	existing, err := c.GetRobotFederation(organization, shortName)
	if err != nil {
		return err
	}
	merged := mergeFederationIDs(existing, entries)
	payload, err := json.Marshal(merged)
	if err != nil {
		return fmt.Errorf("failed to marshal robot federation: %w", err)
	}

	url, err := c.robotFederationURL(organization, shortName)
	if err != nil {
		return err
	}
	resp, err := c.doRequest(url, http.MethodPost, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	statusCode := resp.GetStatusCode()
	if statusCode != http.StatusOK && statusCode != http.StatusCreated && statusCode != http.StatusNoContent {
		return federationStatusError("replace robot federation", shortName, resp)
	}
	stored, err := c.GetRobotFederation(organization, shortName)
	if err != nil {
		return err
	}
	if !federationDocumentsMatch(stored, entries) {
		// The stored document is not the requested registry-only policy. Remove it
		// before returning, including when a broader audience or api_scopes list
		// is still present on a robot that already has a repository grant.
		if deleteErr := c.DeleteRobotFederation(organization, shortName); deleteErr != nil {
			return fmt.Errorf("quay federation for robot %s did not persist the requested audiences: %w", shortName, deleteErr)
		}
		return fmt.Errorf("quay federation for robot %s did not persist the requested audiences", shortName)
	}
	return nil
}

func federationDocumentsMatch(stored, desired []RobotFederationConfig) bool {
	if len(stored) != len(desired) {
		return false
	}
	storedByKey := map[string][]string{}
	for _, entry := range stored {
		if len(entry.APIScopes) > 0 {
			return false
		}
		storedByKey[entry.Issuer+"\n"+entry.Subject] = entry.Audiences
	}
	for _, entry := range desired {
		audiences, ok := storedByKey[entry.Issuer+"\n"+entry.Subject]
		if !ok || !equalStringSlice(audiences, entry.Audiences) {
			return false
		}
	}
	return true
}

func equalStringSlice(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// DeleteRobotFederation removes every federation binding on the robot.
// A 404 is success: the document is already gone.
func (c *QuayClient) DeleteRobotFederation(organization, robotName string) error {
	url, err := c.robotFederationURL(organization, robotName)
	if err != nil {
		return err
	}
	resp, err := c.doRequest(url, http.MethodDelete, nil)
	if err != nil {
		return err
	}
	if resp.GetStatusCode() == http.StatusNoContent || resp.GetStatusCode() == http.StatusNotFound {
		return nil
	}
	return federationStatusError("delete robot federation", robotName, resp)
}

func mergeFederationIDs(existing, desired []RobotFederationConfig) []RobotFederationConfig {
	ids := make(map[string]string, len(existing))
	for _, entry := range existing {
		if entry.ID == "" {
			continue
		}
		ids[federationIdentity(entry.Issuer, entry.Subject)] = entry.ID
	}
	merged := make([]RobotFederationConfig, len(desired))
	for i, entry := range desired {
		merged[i] = RobotFederationConfig{
			ID:        entry.ID,
			Issuer:    entry.Issuer,
			Subject:   entry.Subject,
			Audiences: append([]string(nil), entry.Audiences...),
		}
		if merged[i].ID == "" {
			merged[i].ID = ids[federationIdentity(entry.Issuer, entry.Subject)]
		}
	}
	return merged
}

func federationIdentity(issuer, subject string) string {
	return issuer + "\n" + subject
}

func decodeRobotFederation(resp *QuayResponse) ([]RobotFederationConfig, error) {
	body := bytes.TrimSpace(resp.body)
	if len(body) == 0 || string(body) == "null" {
		return []RobotFederationConfig{}, nil
	}
	if body[0] == '[' {
		var entries []RobotFederationConfig
		if err := json.Unmarshal(body, &entries); err != nil {
			return nil, fmt.Errorf("failed to unmarshal robot federation: %w", err)
		}
		if entries == nil {
			return []RobotFederationConfig{}, nil
		}
		return entries, nil
	}
	var wrapped struct {
		FederationConfig []RobotFederationConfig `json:"federation_config"`
	}
	if err := json.Unmarshal(body, &wrapped); err != nil {
		return nil, fmt.Errorf("failed to unmarshal robot federation: %w", err)
	}
	if wrapped.FederationConfig == nil {
		return []RobotFederationConfig{}, nil
	}
	return wrapped.FederationConfig, nil
}

func federationStatusError(action, robotName string, resp *QuayResponse) error {
	message := action
	data := &QuayError{}
	if err := resp.GetJson(data); err == nil {
		switch {
		case data.ErrorMessage != "":
			message = data.ErrorMessage
		case data.Error != "":
			message = data.Error
		case data.Message != "":
			message = data.Message
		}
	}
	return fmt.Errorf("%s for robot %s. Status code: %d, message: %s", action, robotName, resp.GetStatusCode(), message)
}
