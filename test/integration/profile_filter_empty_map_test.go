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

package integration

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	profileModel "github.com/wso2/identity-customer-data-service/internal/profile/model"
	profileService "github.com/wso2/identity-customer-data-service/internal/profile/service"
	profileSchema "github.com/wso2/identity-customer-data-service/internal/profile_schema/model"
	schemaService "github.com/wso2/identity-customer-data-service/internal/profile_schema/service"
	"github.com/wso2/identity-customer-data-service/internal/system/constants"
	"github.com/wso2/identity-customer-data-service/test/setup"
)

// Test_FilterWithEmptyMaps filters on traits and identity attributes while the
// organization holds profiles with no traits or no identity attributes. An
// empty map is stored as the JSON text null, which SQL Server's JSON_VALUE
// rejects, so one such profile used to fail every filter on that column.
func Test_FilterWithEmptyMaps(t *testing.T) {
	org := setup.TestOrg(t, fmt.Sprintf("filter-empty-maps-%d", time.Now().UnixNano()))
	ctx := context.Background()
	profileSvc := profileService.GetProfilesService()
	profileSchemaSvc := schemaService.GetProfileSchemaService()

	attribute := func(name string) profileSchema.ProfileSchemaAttribute {
		return profileSchema.ProfileSchemaAttribute{
			OrgID:         org.ID,
			AttributeID:   uuid.New().String(),
			AttributeName: name,
			ValueType:     constants.StringDataType,
			MergeStrategy: "overwrite",
			Mutability:    constants.MutabilityReadWrite,
		}
	}
	for scope, attrs := range map[string][]profileSchema.ProfileSchemaAttribute{
		constants.IdentityAttributes: {attribute("identity_attributes.email")},
		constants.Traits:             {attribute("traits.tier")},
	} {
		_, err := profileSchemaSvc.AddProfileSchemaAttributesForScope(ctx, attrs, scope, org.ID)
		require.NoError(t, err, "failed to add the %s attributes", scope)
	}

	// One profile with traits only, and one with identity attributes only.
	traitsOnly, err := profileSvc.CreateProfile(ctx,
		profileModel.ProfileRequest{Traits: map[string]any{"tier": "gold"}}, org.ID)
	require.NoError(t, err)
	identityOnly, err := profileSvc.CreateProfile(ctx,
		profileModel.ProfileRequest{IdentityAttributes: map[string]any{"email": "alice@example.com"}}, org.ID)
	require.NoError(t, err)

	for filter, want := range map[string]string{
		"traits.tier eq gold":                            traitsOnly.ProfileID,
		"traits.tier co ol":                              traitsOnly.ProfileID,
		"identity_attributes.email eq alice@example.com": identityOnly.ProfileID,
		"identity_attributes.email co example":           identityOnly.ProfileID,
	} {
		profiles, _, err := profileSvc.GetAllProfilesWithFilterCursor(ctx, org.ID, []string{filter}, 10, nil)
		require.NoError(t, err, filter)
		require.Len(t, profiles, 1, filter)
		require.Equal(t, want, profiles[0].ProfileID, filter)
	}
}
