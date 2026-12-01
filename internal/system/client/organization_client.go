/*
 * Copyright (c) 2026, Choreo Labs LLC. (https://choreolabs.com).
 *
 * Choreo Labs licenses this file to you under the Apache License,
 * Version 2.0 (the "License"); you may not use this file except
 * in compliance with the License.
 * You may obtain a copy of the License at
 *
 * http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing,
 * software distributed under the License is distributed on an
 * "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
 * KIND, either express or implied.  See the License for the
 * specific language governing permissions and limitations
 * under the License.
 */

package client

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/wso2/identity-customer-data-service/internal/system/config"
	"github.com/wso2/identity-customer-data-service/internal/system/constants"
	errors2 "github.com/wso2/identity-customer-data-service/internal/system/errors"
	"github.com/wso2/identity-customer-data-service/internal/system/log"
)

// ISOrganization is an organization from the IS organization management API.
type ISOrganization struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	OrgHandle string `json:"orgHandle"`
	Status    string `json:"status"`
	Parent    *struct {
		ID string `json:"id"`
	} `json:"parent,omitempty"`
}

type isOrganizationList struct {
	Organizations []ISOrganization `json:"organizations"`
	Links         []struct {
		Href string `json:"href"`
		Rel  string `json:"rel"`
	} `json:"links"`
}

// GetSelfOrganization returns the organization that primaryHandle names. The bool is false when the
// organization does not exist.
func (c *IdentityClient) GetSelfOrganization(orgHandle string) (ISOrganization, bool, error) {
	token, err := c.FetchToken(orgHandle)
	if err != nil {
		return ISOrganization{}, false, err
	}
	return c.GetSelfOrganizationWithToken(orgHandle, token)
}

// GetSelfOrganizationWithToken reads the organization of orgHandle with the given
// token, as a token of a client that is not stored yet.
func (c *IdentityClient) GetSelfOrganizationWithToken(orgHandle, token string) (ISOrganization, bool, error) {
	var org ISOrganization
	endpoint := fmt.Sprintf("https://%s/t/%s/api/server/v1/organizations/self", c.BaseURL, url.PathEscape(orgHandle))
	status, err := c.getJSONWithToken(endpoint, token, &org)
	if status == http.StatusNotFound {
		return org, false, nil
	}
	if err != nil {
		return org, false, err
	}
	return org, true, nil
}

// GetOrganization returns a descendant organization of the primary organization. The bool is false
// when the organization does not exist.
func (c *IdentityClient) GetOrganization(primaryHandle, orgID string) (ISOrganization, bool, error) {
	var org ISOrganization
	endpoint := fmt.Sprintf("https://%s/t/%s/api/server/v1/organizations/%s", c.BaseURL,
		url.PathEscape(primaryHandle), url.PathEscape(orgID))
	status, err := c.getJSON(endpoint, primaryHandle, &org)
	if status == http.StatusNotFound {
		return org, false, nil
	}
	if err != nil {
		return org, false, err
	}
	return org, true, nil
}

// ListDescendantOrganizations returns all organizations below the primary organization.
func (c *IdentityClient) ListDescendantOrganizations(primaryHandle string) ([]ISOrganization, error) {
	listURL := url.URL{
		Scheme:   "https",
		Host:     c.BaseURL,
		Path:     "/t/" + primaryHandle + "/api/server/v1/organizations",
		RawPath:  "/t/" + url.PathEscape(primaryHandle) + "/api/server/v1/organizations",
		RawQuery: "recursive=true&limit=100",
	}
	next := listURL.String()
	var all []ISOrganization
	for pages := 1; next != ""; pages++ {
		if pages%100 == 0 {
			log.GetLogger().Info(fmt.Sprintf("Read %d pages (%d organizations) of the tree of primary "+
				"organization '%s'.", pages, len(all), primaryHandle))
		}
		var page isOrganizationList
		if _, err := c.getJSON(next, primaryHandle, &page); err != nil {
			return nil, err
		}
		all = append(all, page.Organizations...)
		next = ""
		for _, link := range page.Links {
			if link.Rel != "next" || link.Href == "" {
				continue
			}
			pageURL, err := nextPageURL(listURL, link.Href)
			if err != nil {
				return nil, errors2.NewServerError(errors2.ErrorMessage{
					Code:        errors2.OrganizationSync.Code,
					Message:     errors2.OrganizationSync.Message,
					Description: fmt.Sprintf("IS returned a next link that cannot be read: %q", link.Href),
				}, err)
			}
			next = pageURL
		}
	}
	return all, nil
}

// nextPageURL builds the request for the next page of an organization list.
func nextPageURL(listURL url.URL, href string) (string, error) {
	link, err := url.Parse(href)
	if err != nil {
		return "", err
	}
	if (link.Host != "" && !strings.EqualFold(link.Host, listURL.Host)) ||
		(link.Scheme != "" && !strings.EqualFold(link.Scheme, "https")) {
		log.GetLogger().Warn(fmt.Sprintf("IS returned a next link to '%s://%s'. CDS reads the next page "+
			"from the configured IS host, '%s', over HTTPS.", link.Scheme, link.Host, listURL.Host))
	}
	listURL.RawQuery = link.RawQuery
	return listURL.String(), nil
}

// getJSON sends a GET request with a token for the organization, and decodes a 200 response into
// out. It returns the HTTP status.
func (c *IdentityClient) getJSON(endpoint, orgHandle string, out interface{}) (int, error) {
	token, err := c.FetchToken(orgHandle)
	if err != nil {
		return 0, err
	}
	return c.getJSONWithToken(endpoint, token, out)
}

func (c *IdentityClient) getJSONWithToken(endpoint, token string, out interface{}) (int, error) {
	failed := func(desc string, cause error) error {
		return errors2.NewServerError(errors2.ErrorMessage{
			Code:        errors2.OrganizationSync.Code,
			Message:     errors2.OrganizationSync.Message,
			Description: desc,
		}, cause)
	}

	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return 0, failed("Failed to create the request: "+endpoint, err)
	}
	if config.GetCDSRuntime().Config.AuthServer.IsSystemAppGrantEnabled {
		req.Header.Set("Authorization", constants.SystemAppHeader+constants.SpaceSeparator+token)
	} else {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Accept", "application/json")

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return 0, failed("Failed to call: "+endpoint, err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, failed("Failed to read the response of: "+endpoint, err)
	}
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, failed(fmt.Sprintf("%s returned status %d: %s", endpoint, resp.StatusCode,
			strings.TrimSpace(string(body))), fmt.Errorf("status %d", resp.StatusCode))
	}
	if err := json.Unmarshal(body, out); err != nil {
		return resp.StatusCode, failed("Failed to parse the response of: "+endpoint, err)
	}
	return resp.StatusCode, nil
}
