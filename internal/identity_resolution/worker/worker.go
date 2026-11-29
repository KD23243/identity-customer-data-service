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

// Package worker runs identity resolution in the background: it indexes profiles, scores their candidates,
// and merges each pair or raises a review task for it.
package worker

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"

	"github.com/wso2/identity-customer-data-service/internal/identity_resolution/engine"
	"github.com/wso2/identity-customer-data-service/internal/identity_resolution/model"
	irStore "github.com/wso2/identity-customer-data-service/internal/identity_resolution/store"
	profileModel "github.com/wso2/identity-customer-data-service/internal/profile/model"
	profileStore "github.com/wso2/identity-customer-data-service/internal/profile/store"
	"github.com/wso2/identity-customer-data-service/internal/system/config"
	"github.com/wso2/identity-customer-data-service/internal/system/constants"
	"github.com/wso2/identity-customer-data-service/internal/system/database"
	"github.com/wso2/identity-customer-data-service/internal/system/log"
	"github.com/wso2/identity-customer-data-service/internal/system/workers"
	urModel "github.com/wso2/identity-customer-data-service/internal/unification_rules/model"
	urService "github.com/wso2/identity-customer-data-service/internal/unification_rules/service"
)

// ResolveProfileAsync looks for profiles that match the profile under the organization's active unification
// rules, and merges them or raises review tasks.
//
// It returns the database failures that stopped the evaluation, so that the caller can run it again when
// they are transient. Running it again is safe: what it already did is found and kept, or done once more.
func ResolveProfileAsync(ctx context.Context, orgID string, profile profileModel.Profile) error {
	logger := log.GetLogger()

	freshProfile, err := profileStore.GetProfile(ctx, profile.ProfileID, orgID)
	if err != nil {
		return fmt.Errorf("fetch profile '%s': %w", profile.ProfileID, err)
	}
	if freshProfile == nil {
		return nil
	}

	flatAttrs := flattenProfile(freshProfile)

	// Load unification rules for blocking key generation and scoring/merge decisions.
	rawRules, err := urService.GetUnificationRuleService().GetUnificationRules(ctx, orgID)
	if err != nil {
		return fmt.Errorf("load the unification rules of org '%s': %w", orgID, err)
	}

	rules := urModel.ActiveSortedByPriority(rawRules, constants.AttributeTypePrimitiveExact,
		constants.UnificationMethodDeterministic, constants.DefaultMatchStrength,
		constants.DefaultMismatchStrength)
	if !config.GetCDSRuntime().Config.IdentityResolution.FuzzyMatchingEnabled {
		rules = urModel.AsExactMatching(rules)
	}
	if len(rules) == 0 {
		return nil
	}

	// Check if profile has any attributes matching active rules.
	hasMatchingAttr := false
	for _, rule := range rules {
		if v, ok := flatAttrs[rule.PropertyName]; ok && v != nil {
			hasMatchingAttr = true
			break
		}
	}
	if !hasMatchingAttr {
		// An update can remove the last value a rule matched on. Returning without touching
		// the index would leave the profile discoverable under its old keys, so it keeps
		// matching on data it no longer has.
		err := irStore.DeleteBlockingKeys(ctx, orgID, freshProfile.ProfileID)
		if database.IsTransient(err) {
			return fmt.Errorf("clear the stale blocking keys of '%s': %w", freshProfile.ProfileID, err)
		}
		if err != nil {
			logger.Warn(fmt.Sprintf("AsyncWorker: failed to clear stale blocking keys for '%s'",
				freshProfile.ProfileID), log.Error(err))
		}
		return nil
	}

	// Generate blocking keys from unification rules.
	blockingKeys := engine.GenerateBlockingKeysFromRules(flatAttrs, rules)

	if len(blockingKeys) > 0 {
		err := irStore.UpsertBlockingKeys(ctx, freshProfile.ProfileID, orgID, blockingKeys)
		if database.IsTransient(err) {
			return fmt.Errorf("index profile '%s' in blocking_keys: %w", freshProfile.ProfileID, err)
		}
		if err != nil {
			logger.Warn(fmt.Sprintf("AsyncWorker: failed to index profile '%s' in blocking_keys",
				freshProfile.ProfileID), log.Error(err))
		}
	}

	excludeID := freshProfile.ProfileID
	parentID := ""
	if freshProfile.ProfileStatus != nil && freshProfile.ProfileStatus.ReferenceProfileID != "" {
		parentID = freshProfile.ProfileStatus.ReferenceProfileID
	}

	// The engine logs a lookup that fails and goes on without its candidates. A transient failure is
	// kept, so the evaluation runs again rather than miss a match.
	var transientErr error
	keepTransient := func(err error) {
		if transientErr == nil && database.IsTransient(err) {
			transientErr = err
		}
	}

	candidateIDs := engine.FindCandidatesByIndex(blockingKeys, orgID, excludeID,
		func(keyOrgId, attr string, values []string, exclude string, max int) ([]string, error) {
			ids, err := irStore.FindCandidateIDsByKeys(ctx, keyOrgId, attr, values, exclude, max)
			keepTransient(err)
			return ids, err
		})
	if transientErr != nil {
		return fmt.Errorf("find the candidates of '%s': %w", freshProfile.ProfileID, transientErr)
	}

	if parentID != "" {
		filtered := make([]string, 0, len(candidateIDs))
		for _, id := range candidateIDs {
			if id != parentID {
				filtered = append(filtered, id)
			}
		}
		candidateIDs = filtered
	}

	if len(candidateIDs) == 0 {
		return nil
	}

	candidateProfiles, err := irStore.GetProfilesByIDs(ctx, candidateIDs)
	if err != nil {
		return fmt.Errorf("load the candidate profiles of '%s': %w", freshProfile.ProfileID, err)
	}

	profileMap := make(map[string]*model.ProfileData, len(candidateProfiles))
	for i := range candidateProfiles {
		profileMap[candidateProfiles[i].ProfileID] = &candidateProfiles[i]
	}

	// Resolve child candidates to their master profiles.
	// If a candidate is a child (merged into a master), replace it with the master ID.
	// This prevents creating redundant review tasks for both a master and its child
	// against the same candidate profile because they share the same data.
	{
		resolvedIDs := make([]string, 0, len(candidateIDs))
		seen := make(map[string]bool)
		for _, cid := range candidateIDs {
			candidate, exists := profileMap[cid]
			if !exists {
				continue
			}
			resolvedID := cid
			if candidate.IsChild() {
				masterID := candidate.ReferenceProfileID
				// Skip if the master is the incoming profile itself.
				if masterID == freshProfile.ProfileID {
					continue
				}
				// Skip if the master is the parent we already excluded.
				if masterID == parentID {
					continue
				}
				resolvedID = masterID
				// Load master into profileMap if not already there.
				if _, ok := profileMap[masterID]; !ok {
					masterProfiles, loadErr := irStore.GetProfilesByIDs(ctx, []string{masterID})
					if loadErr != nil || len(masterProfiles) == 0 {
						logger.Warn(
							fmt.Sprintf("AsyncWorker: could not load master '%s' for child '%s', skipping child",
								masterID, cid),
						)
						continue
					}
					profileMap[masterID] = &masterProfiles[0]
				}
			}
			if !seen[resolvedID] {
				seen[resolvedID] = true
				resolvedIDs = append(resolvedIDs, resolvedID)
			}
		}
		candidateIDs = resolvedIDs
	}

	if len(candidateIDs) == 0 {
		return nil
	}

	thresholds := model.LoadThresholds(ctx, orgID)
	scoringCtx := engine.ScoringContext{
		OrgID:      orgID,
		Thresholds: thresholds,
		ValueFrequency: func(keyOrgId, attr, keyValue string) (int, error) {
			count, err := irStore.CountProfilesByBlockingKey(ctx, keyOrgId, attr, keyValue)
			keepTransient(err)
			return count, err
		},
	}

	var scored []scoredCandidate

	for _, candidateID := range candidateIDs {
		candidate, exists := profileMap[candidateID]
		if !exists {
			continue
		}

		evaluation := engine.EvaluateCandidate(flatAttrs, candidate, rules, scoringCtx)

		if evaluation.Score >= thresholds.ManualReview {
			scored = append(scored, scoredCandidate{
				id:          candidateID,
				score:       evaluation.Score,
				similarity:  evaluation.Similarity,
				breakdown:   evaluation.Breakdown,
				explanation: evaluation.Explanation,
			})
		}
	}

	if transientErr != nil {
		// A value scored without its frequency can be taken for a rare one.
		return fmt.Errorf("score the candidates of '%s': %w", freshProfile.ProfileID, transientErr)
	}
	if len(scored) == 0 {
		return nil
	}

	sort.Slice(scored, func(i, j int) bool {
		return scored[i].score > scored[j].score
	})

	// Drop candidates an administrator has already decided are different people, unless
	// this evaluation is materially stronger than the one they rejected. A pair that comes
	// back goes to an administrator again, never straight to a merge: the new evidence can
	// score for an automatic merge, and merging on it would overturn a human decision with
	// no human involved.
	rejections, err := irStore.GetRejectionsForProfile(ctx, orgID, freshProfile.ProfileID)
	if err != nil {
		// Without them, a pair an administrator rejected could merge.
		return fmt.Errorf("load the rejections of '%s': %w", freshProfile.ProfileID, err)
	}
	reconsidered := map[string]bool{}
	if len(rejections) > 0 {
		var filtered []scoredCandidate
		for _, sc := range scored {
			rejection, wasRejected := rejections[sc.id]
			if wasRejected {
				if !rejection.ShouldReconsider(sc.similarity, sc.breakdown, thresholds.ManualReview) {
					continue
				}
				reconsidered[sc.id] = true
				previous := rejection.MatchScore
				sc.explanation = sc.explanation.WithReason(model.ReviewReason{
					Code: model.ReasonRejectionReconsidered,
					RuleIDs: sc.explanation.RuleIDsFor(
						rejection.NewlyAgreeing(sc.breakdown, thresholds.ManualReview)),
					PreviousSimilarity: &previous,
				})
			}
			filtered = append(filtered, sc)
		}
		scored = filtered
		if len(scored) == 0 {
			return nil
		}
	}

	// Filter out unmergeable pairs: two permanent profiles with different user IDs can never be merged,
	// so creating review tasks for them is pointless.
	if freshProfile.UserID != "" {
		var mergeable []scoredCandidate
		for _, sc := range scored {
			candidate := profileMap[sc.id]
			if candidate.UserID != "" && candidate.UserID != freshProfile.UserID {
				continue
			}
			mergeable = append(mergeable, sc)
		}
		scored = mergeable
		if len(scored) == 0 {
			return nil
		}
	}

	merged := false
	var mergedMaster *profileModel.Profile
	var remaining []scoredCandidate

	for i, sc := range scored {
		decision := model.Decide(sc.score, thresholds)

		if decision == constants.DecisionAutoMerge && !reconsidered[sc.id] {
			matchedProfile, loadErr := profileStore.GetProfile(ctx, sc.id, orgID)
			if database.IsTransient(loadErr) {
				return fmt.Errorf("load matched profile '%s' for auto-merge: %w", sc.id, loadErr)
			}
			if loadErr != nil || matchedProfile == nil {
				logger.Error(fmt.Sprintf("AsyncWorker: failed to load matched profile '%s' for auto-merge", sc.id))
				if err := insertReviewTask(
					ctx,
					orgID,
					freshProfile.ProfileID,
					sc.withReason(model.ReasonAutoMergeFailed),
					thresholds.ManualReview,
					rejections,
				); err != nil {
					return err
				}
				continue
			}

			// Attribute the merge to the rule that actually drove it, so the child
			// reference records why rather than a generic "auto_merge".
			// Attribute the merge to the rule that drove it, so the child reference
			// records why rather than a generic "auto_merge".
			mergeReason := constants.MergeReasonAutoMerge
			if ruleName, found := urModel.PrimaryRuleName(sc.breakdown, rules, thresholds.ManualReview,
				thresholds.DeterministicMatchDecisive); found {
				mergeReason = ruleName
			}

			// The surviving master is whichever profile the merge promoted — it is not
			// necessarily matchedProfile. A permanent profile wins over a temporary one,
			// and two temporary profiles are both demoted under a brand-new master.
			survivingMaster, mergeErr := workers.MergeMatchedProfiles(
				ctx,
				orgID,
				*matchedProfile,
				*freshProfile,
				mergeReason,
			)
			if errors.Is(mergeErr, workers.ErrMergeStale) {
				// Another job merged one of the two after they were scored. Nothing was
				// written, and the next runs match whichever is still apart against the
				// master that job made.
				logger.Info(fmt.Sprintf("AsyncWorker: '%s' or '%s' was merged by another job after they were "+
					"scored, so both are resolved again", matchedProfile.ProfileID, freshProfile.ProfileID))
				workers.RequeueAsMasters(ctx, orgID, matchedProfile.ProfileID, freshProfile.ProfileID)
				return nil
			}
			if database.IsTransient(mergeErr) {
				// The merge wrote nothing, and it can succeed when the evaluation runs again.
				return fmt.Errorf("auto-merge '%s' → '%s': %w", matchedProfile.ProfileID, freshProfile.ProfileID,
					mergeErr)
			}
			if mergeErr != nil {
				// Merge failed so not mark merged=true, not write audit log, not
				// cascade-cancel related tasks.
				logger.Error(fmt.Sprintf("AsyncWorker: auto-merge failed for '%s' → '%s' — falling back to review task",
					matchedProfile.ProfileID, freshProfile.ProfileID), log.Error(mergeErr))
				if err := insertReviewTask(
					ctx,
					orgID,
					freshProfile.ProfileID,
					sc.withReason(model.ReasonAutoMergeFailed),
					thresholds.ManualReview,
					rejections,
				); err != nil {
					return err
				}
				continue
			}
			if survivingMaster == nil {
				// Pair turned out to be unmergeable — surface it for review instead.
				if err := insertReviewTask(
					ctx,
					orgID,
					freshProfile.ProfileID,
					sc.withReason(model.ReasonAutoMergeFailed),
					thresholds.ManualReview,
					rejections,
				); err != nil {
					return err
				}
				continue
			}
			merged = true
			mergedMaster = survivingMaster
			remaining = scored[i+1:]
			break
		}

		if err := insertReviewTask(ctx, orgID, freshProfile.ProfileID, sc, thresholds.ManualReview,
			rejections); err != nil {
			return err
		}
	}

	if merged {
		// The merge cancelled the pending review tasks of both profiles and queued their profiles
		// to be evaluated again.

		// Surface remaining qualified candidates as review tasks against the new master.
		// Incoming = mergedMaster.ProfileID, the new master is the live entity that holds the matched attributes.
		//
		// One evaluation merges once. A remaining candidate that scored for a merge is left to an
		// evaluation of the new master instead of being held for review, which merges it or holds
		// it for a reason of its own. Otherwise the outcome would depend on which of several related
		// profiles happened to be evaluated last, and with parallel workers that is a matter of
		// timing.
		evaluateMasterAgain := false
		for _, sc := range remaining {
			decision := model.Decide(sc.score, thresholds)
			if decision == constants.DecisionAutoMerge && !reconsidered[sc.id] {
				evaluateMasterAgain = true
				continue
			}
			if decision == constants.DecisionAutoMerge || decision == constants.DecisionManualReview {
				if err := insertReviewTask(ctx, orgID, mergedMaster.ProfileID, sc, thresholds.ManualReview,
					rejections); err != nil {
					return err
				}
			}
		}
		if evaluateMasterAgain {
			workers.EnqueueProfileForProcessing(profileModel.Profile{ProfileID: mergedMaster.ProfileID, OrgID: orgID})
		}
	}
	return nil
}

// insertReviewTask records a pair for an administrator to decide on.
//
// The caller passes the rejections it already loaded rather than having this re-read them:
// one evaluation can raise several tasks, and re-fetching the same set per task was a query
// each time for data already in memory.
//
// It returns the error of a task it failed to raise on a transient database failure, which raising it
// again can get past. Other failures are logged.
func insertReviewTask(ctx context.Context, orgID string, incomingProfileID string, sc scoredCandidate,
	agreementThreshold float64, rejections map[string]model.Rejection) error {
	logger := log.GetLogger()

	if rejection, wasRejected := rejections[sc.id]; wasRejected &&
		!rejection.ShouldReconsider(sc.similarity, sc.breakdown, agreementThreshold) {
		return nil
	}

	explanation := sc.explanation
	task := model.ReviewTask{
		IncomingProfileID:  incomingProfileID,
		CandidateProfileID: sc.id,
		MatchScore:         sc.similarity,
		Status:             constants.ReviewStatusPending,
		ScoreBreakdown:     sc.breakdown,
		Explanation:        &explanation,
	}

	// Workers evaluating both profiles of a pair at the same time would each miss the other's
	// task and raise one in each direction. Raising the task under the locks a merge takes runs
	// the two one after the other, so the second finds the first and flips it.
	//
	// A merge of either profile runs before the task or after it. One after it cancels the task.
	// One before it leaves a profile merged, and the task is not raised: the merge had no task to
	// cancel, and the profile it merged is never evaluated again.
	err := profileStore.RunInTransaction(ctx, func(txCtx context.Context) error {
		if err := profileStore.LockReferenceProfiles(txCtx, orgID, incomingProfileID, sc.id); err != nil {
			return err
		}
		return irStore.InsertReviewTask(txCtx, orgID, task)
	})
	if errors.Is(err, profileStore.ErrProfileMerged) {
		logger.Info(fmt.Sprintf("AsyncWorker: '%s' or '%s' was merged after they were scored, so no review "+
			"task was raised and both are resolved again", incomingProfileID, sc.id))
		workers.RequeueAsMasters(ctx, orgID, incomingProfileID, sc.id)
		return nil
	}
	if errors.Is(err, profileStore.ErrProfileReferenceNotFound) {
		logger.Info(fmt.Sprintf("AsyncWorker: '%s' or '%s' was deleted after they were scored, so no review "+
			"task was raised", incomingProfileID, sc.id))
		return nil
	}
	if database.IsTransient(err) {
		return fmt.Errorf("create review task for '%s' → '%s': %w", incomingProfileID, sc.id, err)
	}
	if err != nil {
		logger.Error(fmt.Sprintf("AsyncWorker: failed to create review task for '%s' → '%s'",
			incomingProfileID, sc.id), log.Error(err))
	}
	return nil
}

// scoredCandidate is a candidate that cleared the review threshold, with what it was
// scored on.
type scoredCandidate struct {
	id string
	// score decides between merging and review; similarity is the same match before any
	// cap, which is what a task and a rejection record.
	score       float64
	similarity  float64
	breakdown   map[string]float64
	explanation model.MatchExplanation
}

// withReason returns the candidate with one more reason it is being held for review.
func (sc scoredCandidate) withReason(code string) scoredCandidate {
	sc.explanation = sc.explanation.WithReason(model.ReviewReason{Code: code})
	return sc
}

// ReindexAfterMerge moves the index from a merged-away profile to the master: it deletes the merged-away
// profile's blocking keys, repoints its rejections to the master, and re-indexes the master from the merged
// profile. Failures are logged, not returned.
func ReindexAfterMerge(ctx context.Context, masterProfileID string, triggerProfileID string, orgID string,
	mergedProfile profileModel.Profile) {
	logger := log.GetLogger()

	if err := irStore.DeleteBlockingKeys(ctx, orgID, triggerProfileID); err != nil {
		logger.Warn(fmt.Sprintf("ReindexAfterMerge: failed to delete trigger '%s' blocking keys", triggerProfileID),
			log.Error(err))
	}

	// The merged-away profile is no longer the addressable entity, so any rejection naming
	// it has to follow it onto the master or the dismissed pair comes straight back.
	if err := irStore.RepointRejectionPairs(ctx, orgID, triggerProfileID, masterProfileID); err != nil {
		logger.Warn(fmt.Sprintf("ReindexAfterMerge: failed to repoint rejection pairs from '%s' to '%s'",
			triggerProfileID, masterProfileID), log.Error(err))
	}

	rawRules, err := urService.GetUnificationRuleService().GetUnificationRules(ctx, orgID)
	if err != nil {
		logger.Warn(fmt.Sprintf("ReindexAfterMerge: failed to load unification rules for org '%s'", orgID),
			log.Error(err))
		return
	}
	rules := urModel.ActiveSortedByPriority(rawRules, constants.AttributeTypePrimitiveExact,
		constants.UnificationMethodDeterministic, constants.DefaultMatchStrength,
		constants.DefaultMismatchStrength)
	if !config.GetCDSRuntime().Config.IdentityResolution.FuzzyMatchingEnabled {
		rules = urModel.AsExactMatching(rules)
	}

	newKeys := engine.GenerateBlockingKeysFromRules(flattenProfile(&mergedProfile), rules)
	if len(newKeys) > 0 {
		if err := irStore.UpsertBlockingKeys(ctx, masterProfileID, orgID, newKeys); err != nil {
			logger.Warn(fmt.Sprintf("ReindexAfterMerge: failed to re-index master '%s'", masterProfileID),
				log.Error(err))
		}
	}
}

func flattenProfile(p *profileModel.Profile) map[string]interface{} {
	flat := make(map[string]interface{})
	model.FlattenMap("traits", p.Traits, flat)
	model.FlattenMap("identity_attributes", p.IdentityAttributes, flat)
	if p.UserID != "" {
		flat["user_id"] = p.UserID
	}
	return flat
}

// indexOrder runs the index jobs of one attribute of one organization one after another, in
// the order the rule changes that started them were made. Without it, a rule switched off and
// at once on again starts a removal and a backfill that run side by side, and a removal that
// ends last leaves the active rule with no index at all.
var indexOrder = struct {
	mu   sync.Mutex
	last map[string]chan struct{}
}{last: map[string]chan struct{}{}}

// runIndexJob starts an index job; tests replace it to control the job context.
var runIndexJob = workers.RunIndexJob

// scheduleIndexJob starts job in the background as an index job (workers.RunIndexJob), after
// every earlier index job of the same attribute in the organization has finished. The order
// is fixed before it returns, so the order of the API calls is the order of the jobs.
func scheduleIndexJob(name, orgID, attributeName string, job func(ctx context.Context)) {
	key := orgID + "|" + attributeName
	done := make(chan struct{})

	indexOrder.mu.Lock()
	previous := indexOrder.last[key]
	indexOrder.last[key] = done
	indexOrder.mu.Unlock()

	finish := func() {
		indexOrder.mu.Lock()
		if indexOrder.last[key] == done {
			delete(indexOrder.last, key)
		}
		indexOrder.mu.Unlock()
		close(done)
	}

	started := runIndexJob(name, func(ctx context.Context) {
		defer finish()
		if previous != nil {
			select {
			case <-previous:
			case <-ctx.Done():
				return
			}
		}
		job(ctx)
	})
	if !started {
		finish()
	}
}

// StartIndexBackfill indexes the existing profiles of the organization for rule in the
// background. Called when a rule is added active or switched on.
func StartIndexBackfill(orgID string, rule urModel.UnificationRule) {
	scheduleIndexJob("unification rule index backfill", orgID, rule.PropertyName, func(ctx context.Context) {
		IndexNewAttribute(ctx, orgID, rule)
	})
}

// StartIndexRemoval removes the index of an attribute in the background. Called when an
// active rule is switched off or deleted.
func StartIndexRemoval(orgID, attributeName string) {
	scheduleIndexJob("unification rule index removal", orgID, attributeName, func(ctx context.Context) {
		RemoveAttributeIndex(ctx, orgID, attributeName)
	})
}

// StartIndexRebuild replaces the index of an active rule in the background. Called when a
// change to the rule changes the shape of the keys it writes.
func StartIndexRebuild(orgID string, rule urModel.UnificationRule) {
	scheduleIndexJob("unification rule index rebuild", orgID, rule.PropertyName, func(ctx context.Context) {
		RemoveAttributeIndex(ctx, orgID, rule.PropertyName)
		IndexNewAttribute(ctx, orgID, rule)
	})
}

// backfillsInFlight prevents two backfills of the same attribute running at once. Rapid
// toggling of a rule would otherwise start overlapping full-org scans that duplicate each
// other's work and compete for connections.
var backfillsInFlight sync.Map

// IndexNewAttribute generates blocking keys for a specific attribute across all profiles in
// an org. Called when a unification rule is added or activated.
//
// The scan is keyed rather than offset-based so concurrent profile inserts cannot shift a
// row out of the window unread, and progress is logged at both ends because nothing else
// reports on it: a backfill that dies halfway leaves a partially indexed attribute that
// looks exactly like a fully indexed one, and silently under-matches until the next time
// every affected profile happens to be updated.
func IndexNewAttribute(ctx context.Context, orgID string, rule urModel.UnificationRule) {
	logger := log.GetLogger()

	inFlightKey := orgID + "|" + rule.PropertyName
	if _, running := backfillsInFlight.LoadOrStore(inFlightKey, true); running {
		logger.Info(fmt.Sprintf("Reindexer: backfill already running for '%s' in org '%s', skipping",
			rule.PropertyName, orgID))
		return
	}
	defer backfillsInFlight.Delete(inFlightKey)

	attrType := rule.AttributeType
	if attrType == "" {
		attrType = constants.AttributeTypePrimitiveExact
	}
	method := rule.UnificationMethod
	if method == "" {
		method = constants.UnificationMethodDeterministic
	}
	// The backfill writes keys straight from the rule rather than through the evaluation
	// path, so it has to ask the same question that path asks. Without this, a server with
	// tolerant matching switched off still writes phonetic and LSH keys across every
	// profile in the org the moment a fuzzy-stored rule is toggled active — work the
	// feature is not meant to be doing, and index rows nothing will ever read.
	if method == constants.UnificationMethodFuzzy &&
		!config.GetCDSRuntime().Config.IdentityResolution.FuzzyMatchingEnabled {
		method = constants.UnificationMethodDeterministic
	}

	logger.Info(fmt.Sprintf("Reindexer: starting backfill of '%s' for org '%s'",
		rule.PropertyName, orgID))

	totalIndexed, totalScanned := 0, 0
	afterProfileID := ""

	for {
		profiles, err := irStore.GetProfilesForOrgAfter(ctx, orgID, afterProfileID, constants.GetProfilesPageSize)
		if err != nil {
			logger.Error(fmt.Sprintf(
				"Reindexer: backfill of '%s' for org '%s' ABORTED after %d profiles — the index is incomplete",
				rule.PropertyName, orgID, totalScanned), log.Error(err))
			return
		}
		if len(profiles) == 0 {
			break
		}

		perProfileKeys := make(map[string][]model.BlockingKey, len(profiles))
		for _, p := range profiles {
			afterProfileID = p.ProfileID
			totalScanned++

			values := p.GetAllAttributeValues(rule.PropertyName)
			if len(values) == 0 {
				continue
			}
			var keys []model.BlockingKey
			for _, val := range values {
				keys = append(keys, engine.GenerateBlockingKeys(attrType, method, rule.PropertyName, val)...)
			}
			if len(keys) > 0 {
				perProfileKeys[p.ProfileID] = keys
			}
		}

		if len(perProfileKeys) > 0 {
			if err := irStore.InsertBlockingKeysBatch(ctx, orgID, perProfileKeys); err != nil {
				logger.Error(fmt.Sprintf(
					"Reindexer: batch insert failed for org '%s' at profile '%s' — those profiles are unindexed",
					orgID, afterProfileID), log.Error(err))
			} else {
				totalIndexed += len(perProfileKeys)
			}
		}

		if len(profiles) < constants.GetProfilesPageSize {
			break
		}
	}

	logger.Info(fmt.Sprintf("Reindexer: backfill of '%s' for org '%s' complete — %d of %d profiles indexed",
		rule.PropertyName, orgID, totalIndexed, totalScanned))
}

// RemoveAttributeIndex removes all blocking keys for a specific attribute in an org.
// Called when a unification rule is deleted or deactivated.
func RemoveAttributeIndex(ctx context.Context, orgID string, attributeName string) {
	logger := log.GetLogger()
	if err := irStore.DeleteBlockingKeysByAttribute(ctx, orgID, attributeName); err != nil {
		logger.Error(fmt.Sprintf("Reindexer: failed to remove attribute index '%s'", attributeName), log.Error(err))
	}
}
