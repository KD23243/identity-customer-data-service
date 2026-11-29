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

package handler

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wso2/identity-customer-data-service/internal/identity_resolution/engine"
	profileModel "github.com/wso2/identity-customer-data-service/internal/profile/model"
	profileStore "github.com/wso2/identity-customer-data-service/internal/profile/store"
	"github.com/wso2/identity-customer-data-service/internal/system/constants"
)

// indexWait bounds how long a test waits for a background index job. The jobs touch a
// handful of rows, so they finish in milliseconds; the bound only has to absorb a slow runner.
const indexWait = 5 * time.Second

// indexedAttribute is the trait the rules of these tests match on, and indexedValue its value
// in every profile. The value has punctuation, so the exact and the phone attribute types index
// it differently.
const (
	indexedAttribute = "traits.phone"
	indexedValue     = "+94 (77) 123-4567"
)

// callAndEnd runs a handler the way net/http does: the request's context ends as soon as the
// handler returns. The index jobs a rule change starts outlive the request, so they must not
// run under its context.
func (e *handlerEnv) callAndEnd(t *testing.T, handler http.HandlerFunc, method, body string,
	pathValues map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	ctx, endRequest := context.WithCancel(context.Background())
	defer endRequest()
	request := httptest.NewRequest(method, "/t/"+e.handle+"/cds/api/v1/unification-rules", strings.NewReader(body))
	request = request.WithContext(context.WithValue(ctx, constants.TenantContextKey, e.handle))
	request.Header.Set("Authorization", "Bearer "+e.auth.ValidToken)
	request.Header.Set("Content-Type", "application/json")
	for name, value := range pathValues {
		request.SetPathValue(name, value)
	}
	recorder := httptest.NewRecorder()
	handler(recorder, request)
	endRequest()
	return recorder
}

// insertProfile stores a reference profile with the indexed trait, as a profile that exists
// before a rule does.
func (e *handlerEnv) insertProfile(t *testing.T) string {
	t.Helper()
	now := time.Now().UTC()
	profile := profileModel.Profile{
		ProfileID:          uuid.New().String(),
		OrgID:              e.orgID,
		Traits:             map[string]interface{}{strings.TrimPrefix(indexedAttribute, "traits."): indexedValue},
		IdentityAttributes: map[string]interface{}{},
		CreatedAt:          now,
		UpdatedAt:          now,
		ProfileStatus:      &profileModel.ProfileStatus{IsReferenceProfile: true},
	}
	require.NoError(t, profileStore.InsertProfile(context.Background(), e.orgID, profile))
	return profile.ProfileID
}

// indexKeys returns the blocking keys of the indexed attribute in the organization, as
// "profile_id=key_value", sorted.
func (e *handlerEnv) indexKeys(t *testing.T) []string {
	t.Helper()
	rows, err := e.db.Query(`SELECT profile_id, key_value FROM blocking_keys WHERE org_id = ? AND attribute_name = ?`,
		e.orgID, indexedAttribute)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	keys := []string{}
	for rows.Next() {
		var profileID, keyValue string
		require.NoError(t, rows.Scan(&profileID, &keyValue))
		keys = append(keys, profileID+"="+keyValue)
	}
	require.NoError(t, rows.Err())
	sort.Strings(keys)
	return keys
}

// expectedKeys is what a complete index holds for the given profiles under one attribute type.
func expectedKeys(attrType string, profileIDs ...string) []string {
	generated := engine.GenerateBlockingKeys(attrType, constants.UnificationMethodDeterministic,
		indexedAttribute, indexedValue)
	keys := make([]string, 0, len(generated)*len(profileIDs))
	for _, profileID := range profileIDs {
		for _, key := range generated {
			keys = append(keys, profileID+"="+key.KeyValue)
		}
	}
	sort.Strings(keys)
	return keys
}

// activeExactRuleBody is a request body that adds an active exact-match rule on the indexed
// attribute.
var activeExactRuleBody = fmt.Sprintf(`{"rule_name":"Phone","property_name":%q,"priority":1,"is_active":true,`+
	`"attribute_type":%q,"unification_method":"deterministic"}`,
	indexedAttribute, constants.AttributeTypePrimitiveExact)

// waitForKeys waits until the index of the indexed attribute is exactly want.
func (e *handlerEnv) waitForKeys(t *testing.T, want []string) {
	t.Helper()
	var got []string
	ok := assert.Eventually(t, func() bool {
		got = e.indexKeys(t)
		return assert.ObjectsAreEqual(want, got)
	}, indexWait, 20*time.Millisecond)
	if !ok {
		t.Fatalf("index of %s: want %v, got %v", indexedAttribute, want, got)
	}
}

// TestRuleChangesIndexExistingProfilesAfterTheRequestEnds covers every rule change that starts
// background index work. Each runs on a request whose context ends when the handler returns,
// as it does in the server; before the index jobs had a context of their own, each of them
// failed at its first query with "context canceled".
func TestRuleChangesIndexExistingProfilesAfterTheRequestEnds(t *testing.T) {
	require.NotEqual(t, expectedKeys(constants.AttributeTypePrimitiveExact, "p"),
		expectedKeys(constants.AttributeTypePhone, "p"),
		"the rebuild check needs two attribute types that index the value differently")

	t.Run("adding an active rule backfills the existing profiles", func(t *testing.T) {
		env := newHandlerEnv(t)
		first := env.insertProfile(t)
		second := env.insertProfile(t)

		recorder := env.callAndEnd(t, env.h.AddUnificationRule, http.MethodPost,
			activeExactRuleBody, nil)

		require.Equal(t, http.StatusCreated, recorder.Code, recorder.Body.String())
		env.waitForKeys(t, expectedKeys(constants.AttributeTypePrimitiveExact, first, second))
	})

	t.Run("switching a rule on backfills, and switching it off removes the index", func(t *testing.T) {
		env := newHandlerEnv(t)
		profile := env.insertProfile(t)
		rule := env.addRule(t, "Phone", indexedAttribute, 1) // stored inactive
		ids := map[string]string{"ruleId": rule.RuleID}

		recorder := env.callAndEnd(t, env.h.PatchUnificationRule, http.MethodPatch, `{"is_active":true}`, ids)
		require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
		env.waitForKeys(t, expectedKeys(constants.AttributeTypePrimitiveExact, profile))

		recorder = env.callAndEnd(t, env.h.PatchUnificationRule, http.MethodPatch, `{"is_active":false}`, ids)
		require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
		env.waitForKeys(t, []string{})
	})

	t.Run("switching a rule off and at once on again leaves it indexed", func(t *testing.T) {
		env := newHandlerEnv(t)
		profile := env.insertProfile(t)
		recorder := env.callAndEnd(t, env.h.AddUnificationRule, http.MethodPost,
			activeExactRuleBody, nil)
		require.Equal(t, http.StatusCreated, recorder.Code, recorder.Body.String())
		want := expectedKeys(constants.AttributeTypePrimitiveExact, profile)
		env.waitForKeys(t, want)
		ids := map[string]string{"ruleId": decodeRule(t, recorder).RuleID}

		for i := 0; i < 5; i++ {
			off := env.callAndEnd(t, env.h.PatchUnificationRule, http.MethodPatch, `{"is_active":false}`, ids)
			require.Equal(t, http.StatusOK, off.Code, off.Body.String())
			on := env.callAndEnd(t, env.h.PatchUnificationRule, http.MethodPatch, `{"is_active":true}`, ids)
			require.Equal(t, http.StatusOK, on.Code, on.Body.String())
		}

		// The last change switched the rule on, so once its jobs have run in order the index
		// is complete, and it stays so.
		env.waitForKeys(t, want)
		time.Sleep(100 * time.Millisecond)
		assert.Equal(t, want, env.indexKeys(t))
	})

	t.Run("changing the attribute type of an active rule rebuilds the index", func(t *testing.T) {
		env := newHandlerEnv(t)
		profile := env.insertProfile(t)
		recorder := env.callAndEnd(t, env.h.AddUnificationRule, http.MethodPost,
			activeExactRuleBody, nil)
		require.Equal(t, http.StatusCreated, recorder.Code, recorder.Body.String())
		env.waitForKeys(t, expectedKeys(constants.AttributeTypePrimitiveExact, profile))

		recorder = env.callAndEnd(t, env.h.PatchUnificationRule, http.MethodPatch,
			fmt.Sprintf(`{"attribute_type":%q}`, constants.AttributeTypePhone),
			map[string]string{"ruleId": decodeRule(t, recorder).RuleID})

		require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
		env.waitForKeys(t, expectedKeys(constants.AttributeTypePhone, profile))
	})

	t.Run("deleting an active rule removes its index", func(t *testing.T) {
		env := newHandlerEnv(t)
		profile := env.insertProfile(t)
		recorder := env.callAndEnd(t, env.h.AddUnificationRule, http.MethodPost,
			activeExactRuleBody, nil)
		require.Equal(t, http.StatusCreated, recorder.Code, recorder.Body.String())
		env.waitForKeys(t, expectedKeys(constants.AttributeTypePrimitiveExact, profile))

		recorder = env.callAndEnd(t, env.h.DeleteUnificationRule, http.MethodDelete, "",
			map[string]string{"ruleId": decodeRule(t, recorder).RuleID})

		require.Equal(t, http.StatusNoContent, recorder.Code, recorder.Body.String())
		env.waitForKeys(t, []string{})
	})
}
