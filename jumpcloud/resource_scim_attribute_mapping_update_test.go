package jumpcloud

import (
	"testing"

	"github.com/hashicorp/terraform-plugin-sdk/terraform"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests drive the resource through the SDK's plan and apply path (Diff, then Apply)
// rather than calling Update on a hand-built ResourceData, so they cover what the plan shows
// and what state is saved when an apply fails.

func mappingConfig(source string, appliedOn ...string) map[string]interface{} {
	cfg := map[string]interface{}{
		"idms_id":     testIdmsId,
		"destination": testDefaultRole,
		"source":      source,
		"source_type": "PATH",
	}
	if len(appliedOn) > 0 {
		list := make([]interface{}, 0, len(appliedOn))
		for _, v := range appliedOn {
			list = append(list, v)
		}
		cfg["applied_on"] = list
	}
	return cfg
}

// defaultDestConfig maps userName, the destination of the connector default r1 (source email).
func defaultDestConfig(source string) map[string]interface{} {
	return map[string]interface{}{"idms_id": testIdmsId, "destination": "userName", "source": source, "source_type": "PATH"}
}

func scimPlan(t *testing.T, state *terraform.InstanceState, cfg map[string]interface{}, meta interface{}) *terraform.InstanceDiff {
	t.Helper()
	diff, err := resourceScimAttributeMapping().Diff(state, terraform.NewResourceConfigRaw(cfg), meta)
	require.NoError(t, err)
	return diff
}

func scimApply(t *testing.T, state *terraform.InstanceState, cfg map[string]interface{}, meta interface{}) (*terraform.InstanceState, error) {
	t.Helper()
	diff := scimPlan(t, state, cfg, meta)
	require.NotNil(t, diff, "expected a change to apply")
	return resourceScimAttributeMapping().Apply(state, diff, meta)
}

func planIsClean(diff *terraform.InstanceDiff) bool {
	return diff == nil || diff.Empty()
}

// createdMapping applies cfg to a new resource and returns its state.
func createdMapping(t *testing.T, config interface{}, cfg map[string]interface{}) *terraform.InstanceState {
	t.Helper()
	state, err := scimApply(t, nil, cfg, config)
	require.NoError(t, err)
	require.NotEmpty(t, state.ID)
	return state
}

func nonDefaultRuleIds(fake *fakeIdms) []string {
	var ids []string
	for _, rule := range fake.rules {
		if rule["default"] == false {
			ids = append(ids, rule["id"].(string))
		}
	}
	return ids
}

// An edit of source is the in-place update the console sends: one updateTranslationRule entry
// with the rule id and the four editable fields, nothing else. The rule keeps its id, so the
// plan doesn't touch rule_id, and the next plan is clean.
func TestScimAttributeMappingUpdateEditsRuleInPlace(t *testing.T) {
	fake := newFakeIdms(t)
	config, closeServer := fake.start()
	defer closeServer()

	state := createdMapping(t, config, mappingConfig(testGroupAttrSrc))
	ruleId := state.Attributes["rule_id"]
	require.Len(t, fake.posts, 1)

	cfg2 := mappingConfig("jcGroups.attributes.other")
	diff := scimPlan(t, state, cfg2, config)
	require.NotNil(t, diff)
	assert.False(t, diff.RequiresNew(), "a source change edits in place, not by replacing the resource")
	assert.NotContains(t, diff.Attributes, "rule_id", "the rule keeps its id")

	state2, err := scimApply(t, state, cfg2, config)
	require.NoError(t, err)

	require.Len(t, fake.posts, 2, "the edit must be a single write")
	post := fake.posts[1]
	assert.Equal(t, []interface{}{}, post["insertTranslationRule"])
	assert.Equal(t, []interface{}{}, post["deleteTranslationRuleObjectIds"])
	assert.Equal(t, "USER", post["resourceType"])
	update := post["updateTranslationRule"].([]interface{})
	require.Len(t, update, 1)
	entry := update[0].(map[string]interface{})
	assert.Len(t, entry, 2, "only the id and the translationRule")
	assert.Equal(t, ruleId, entry["id"])
	assert.Equal(t, map[string]interface{}{
		"appliedOn":   []interface{}{"CREATE", "UPDATE"},
		"destination": testDefaultRole,
		"source":      "jcGroups.attributes.other",
		"sourceType":  "PATH",
	}, entry["translationRule"], "exactly the four fields the console sends")

	assert.Equal(t, state.ID, state2.ID)
	assert.Equal(t, ruleId, state2.Attributes["rule_id"])
	assert.Equal(t, "jcGroups.attributes.other", state2.Attributes["source"])
	assert.Equal(t, []string{ruleId}, nonDefaultRuleIds(fake), "still one rule, the same one")
	assert.True(t, planIsClean(scimPlan(t, state2, cfg2, config)), "the next plan must be clean")
}

func TestScimAttributeMappingUpdateChangesAppliedOnInPlace(t *testing.T) {
	fake := newFakeIdms(t)
	config, closeServer := fake.start()
	defer closeServer()

	state := createdMapping(t, config, mappingConfig(testGroupAttrSrc))
	cfg2 := mappingConfig(testGroupAttrSrc, "UPDATE")

	state2, err := scimApply(t, state, cfg2, config)
	require.NoError(t, err)

	assert.Equal(t, state.ID, state2.ID)
	assert.Equal(t, "1", state2.Attributes["applied_on.#"])
	assert.Equal(t, []interface{}{"UPDATE"}, findScimRuleById(fake.rules, state.Attributes["rule_id"])["appliedOn"])
	assert.True(t, planIsClean(scimPlan(t, state2, cfg2, config)))
}

// Only idms_id and destination still replace the resource.
func TestScimAttributeMappingDestinationAndIdmsIdStillForceNew(t *testing.T) {
	fake := newFakeIdms(t)
	config, closeServer := fake.start()
	defer closeServer()
	state := createdMapping(t, config, mappingConfig(testGroupAttrSrc))

	cfg := mappingConfig(testGroupAttrSrc)
	cfg["destination"] = "urn:ietf:params:scim:schemas:extension:2.0:User.defaultWarehouse"
	assert.True(t, scimPlan(t, state, cfg, config).RequiresNew())

	cfg = mappingConfig(testGroupAttrSrc)
	cfg["idms_id"] = "idms2"
	assert.True(t, scimPlan(t, state, cfg, config).RequiresNew())
}

// A failed edit must leave the old values in state, so the next plan still shows the change.
// Saving the planned values would hide a rule JumpCloud never changed.
func TestScimAttributeMappingUpdateFailureKeepsOldState(t *testing.T) {
	cases := []struct {
		name    string
		cfg     map[string]interface{}
		prepare func(f *fakeIdms)
		wantErr string
	}{
		{
			name:    "the write fails",
			cfg:     mappingConfig("jcGroups.attributes.other"),
			prepare: func(f *fakeIdms) { f.failWrites = true },
			wantErr: "boom",
		},
		{
			name:    "the update is accepted but not applied",
			cfg:     mappingConfig("jcGroups.attributes.other"),
			prepare: func(f *fakeIdms) { f.ignoreUpdates = true },
			wantErr: "isn't stored as sent",
		},
		{
			name:    "the update is accepted but not applied, and the response has no body",
			cfg:     mappingConfig("jcGroups.attributes.other"),
			prepare: func(f *fakeIdms) { f.ignoreUpdates, f.noWriteBody = true, true },
			wantErr: "isn't stored as sent",
		},
		{
			name:    "the rule is gone from the list after the update",
			cfg:     mappingConfig("jcGroups.attributes.other"),
			prepare: func(f *fakeIdms) { f.removeOnUpdate = true },
			wantErr: "no longer in",
		},
		{
			name:    "the rule comes back with different applied_on",
			cfg:     mappingConfig(testGroupAttrSrc, "UPDATE"),
			prepare: func(f *fakeIdms) { f.forceAppliedOn = []interface{}{"CREATE", "UPDATE"} },
			wantErr: "isn't stored as sent",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeIdms(t)
			config, closeServer := fake.start()
			defer closeServer()
			state := createdMapping(t, config, mappingConfig(testGroupAttrSrc))
			tc.prepare(fake)

			after, err := scimApply(t, state, tc.cfg, config)

			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
			require.NotNil(t, after)
			assert.Equal(t, state.ID, after.ID)
			assert.Equal(t, testGroupAttrSrc, after.Attributes["source"], "state must keep the old source")
			assert.False(t, planIsClean(scimPlan(t, after, tc.cfg, config)), "the change must still show in the next plan")
		})
	}
}

// An edit works the same when the write response has no body: the list is what confirms it.
func TestScimAttributeMappingUpdateWithoutResponseBody(t *testing.T) {
	fake := newFakeIdms(t)
	fake.noWriteBody = true
	config, closeServer := fake.start()
	defer closeServer()

	state := createdMapping(t, config, mappingConfig(testGroupAttrSrc))
	cfg2 := mappingConfig("jcGroups.attributes.other")
	state2, err := scimApply(t, state, cfg2, config)
	require.NoError(t, err)
	assert.Equal(t, state.ID, state2.ID)
	assert.True(t, planIsClean(scimPlan(t, state2, cfg2, config)))
}

// A rule deleted on the JumpCloud side between refresh and apply is just a new rule: one
// insert, nothing else, and it is the one case where the id changes.
func TestScimAttributeMappingUpdateOfDeletedRuleCreatesNewOne(t *testing.T) {
	fake := newFakeIdms(t)
	config, closeServer := fake.start()
	defer closeServer()
	state := createdMapping(t, config, mappingConfig(testGroupAttrSrc))
	fake.rules = fake.rules[:2] // only the two connector defaults are left
	writes := len(fake.posts)

	cfg2 := mappingConfig("jcGroups.attributes.other")
	state2, err := scimApply(t, state, cfg2, config)
	require.NoError(t, err)

	require.Len(t, fake.posts, writes+1)
	assert.Equal(t, []interface{}{}, fake.posts[writes]["updateTranslationRule"])
	assert.Equal(t, []interface{}{}, fake.posts[writes]["deleteTranslationRuleObjectIds"])
	assert.Len(t, fake.posts[writes]["insertTranslationRule"], 1)
	assert.NotEqual(t, state.ID, state2.ID)
	assert.Equal(t, "jcGroups.attributes.other", state2.Attributes["source"])
	assert.Equal(t, []string{state2.Attributes["rule_id"]}, nonDefaultRuleIds(fake))
	assert.True(t, planIsClean(scimPlan(t, state2, cfg2, config)))
}

// A refresh that finds the rule gone drops it from state, so the next plan is a create.
func TestScimAttributeMappingRuleDeletedOnJumpCloudSideLeavesState(t *testing.T) {
	fake := newFakeIdms(t)
	config, closeServer := fake.start()
	defer closeServer()
	state := createdMapping(t, config, mappingConfig(testGroupAttrSrc))
	fake.rules = fake.rules[:2]

	d := resourceScimAttributeMapping().Data(state)
	require.NoError(t, resourceScimAttributeMappingRead(d, config))
	assert.Empty(t, d.Id(), "a rule that is gone must leave state")
}

// The configuration is the source of truth. The update call carries the destination, so when the
// rule's destination was changed outside Terraform and the state is stale (applied without a
// refresh, or changed since), the edit sends the configured destination and moves the rule back.
func TestScimAttributeMappingUpdateMovesBackADestinationChangedOutsideTerraform(t *testing.T) {
	fake := newFakeIdms(t)
	config, closeServer := fake.start()
	defer closeServer()
	state := createdMapping(t, config, mappingConfig(testGroupAttrSrc))
	ruleId := state.Attributes["rule_id"]
	findScimRuleById(fake.rules, ruleId)["destination"] = "somewhere.else"
	writes := len(fake.posts)

	cfg2 := mappingConfig("jcGroups.attributes.other")
	state2, err := scimApply(t, state, cfg2, config)
	require.NoError(t, err)

	require.Len(t, fake.posts, writes+1, "one in-place edit")
	entry := fake.posts[writes]["updateTranslationRule"].([]interface{})[0].(map[string]interface{})
	assert.Equal(t, ruleId, entry["id"])
	assert.Equal(t, testDefaultRole, entry["translationRule"].(map[string]interface{})["destination"], "the configured destination is sent")
	assert.Equal(t, testDefaultRole, findScimRuleById(fake.rules, ruleId)["destination"], "reality matches the configuration again")
	assert.Equal(t, state.ID, state2.ID)
	assert.Equal(t, "jcGroups.attributes.other", state2.Attributes["source"])
	assert.True(t, planIsClean(scimPlan(t, state2, cfg2, config)))
}

// Moving the rule back must not give a destination two rules; that, and only that, is refused.
func TestScimAttributeMappingUpdateRefusesToMoveBackOntoADestinationAnotherRuleHolds(t *testing.T) {
	fake := newFakeIdms(t)
	config, closeServer := fake.start()
	defer closeServer()
	state := createdMapping(t, config, mappingConfig(testGroupAttrSrc))
	findScimRuleById(fake.rules, state.Attributes["rule_id"])["destination"] = "somewhere.else"
	fake.rules = append(fake.rules, map[string]interface{}{
		"id": "x9", "source": "email", "destination": testDefaultRole, "sourceType": "PATH",
		"default": false, "direction": "EXPORT", "appliedOn": []interface{}{"CREATE", "UPDATE"},
	})
	writes := len(fake.posts)

	after, err := scimApply(t, state, mappingConfig("jcGroups.attributes.other"), config)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "two rules")
	assert.Len(t, fake.posts, writes, "no write should be sent")
	assert.Equal(t, state.ID, after.ID)
	assert.Equal(t, testGroupAttrSrc, after.Attributes["source"])
}

// The usual case: a refresh sees the changed destination, and since destination forces a new
// resource the plan replaces it. The rule at the other destination is deleted and a rule is
// created at the configured one, so reality matches the configuration.
func TestScimAttributeMappingRefreshedOutOfBandDestinationChangeIsReplaced(t *testing.T) {
	fake := newFakeIdms(t)
	config, closeServer := fake.start()
	defer closeServer()
	cfg := mappingConfig(testGroupAttrSrc)
	state := createdMapping(t, config, cfg)
	oldRuleId := state.Attributes["rule_id"]
	findScimRuleById(fake.rules, oldRuleId)["destination"] = "somewhere.else"

	d := resourceScimAttributeMapping().Data(state)
	require.NoError(t, resourceScimAttributeMappingRead(d, config))
	refreshed := d.State()
	require.Equal(t, "somewhere.else", refreshed.Attributes["destination"], "the refresh sees the change")

	diff := scimPlan(t, refreshed, cfg, config)
	require.NotNil(t, diff)
	assert.True(t, diff.RequiresNew(), "a changed destination is a replace")

	state2, err := resourceScimAttributeMapping().Apply(refreshed, diff, config)
	require.NoError(t, err)
	assert.Nil(t, findScimRuleById(fake.rules, oldRuleId), "the rule at the other destination is gone")
	assert.Equal(t, testDefaultRole, state2.Attributes["destination"])
	assert.Equal(t, []string{state2.Attributes["rule_id"]}, nonDefaultRuleIds(fake))
	assert.True(t, planIsClean(scimPlan(t, state2, cfg, config)))
}

// If the rule already has the wanted values (changed to match in the console), nothing is sent.
func TestScimAttributeMappingUpdateSendsNothingWhenRuleAlreadyMatches(t *testing.T) {
	fake := newFakeIdms(t)
	config, closeServer := fake.start()
	defer closeServer()
	state := createdMapping(t, config, mappingConfig(testGroupAttrSrc))
	findScimRuleById(fake.rules, state.Attributes["rule_id"])["source"] = "jcGroups.attributes.other"
	writes := len(fake.posts)

	cfg2 := mappingConfig("jcGroups.attributes.other")
	state2, err := scimApply(t, state, cfg2, config)
	require.NoError(t, err)

	assert.Len(t, fake.posts, writes, "no write should be sent")
	assert.Equal(t, state.ID, state2.ID)
	assert.True(t, planIsClean(scimPlan(t, state2, cfg2, config)))
}

// importedDefault reads the connector default r1 into state, as `terraform import` does.
func importedDefault(t *testing.T, config interface{}) *terraform.InstanceState {
	t.Helper()
	d := resourceScimAttributeMapping().Data(&terraform.InstanceState{ID: testIdmsId + "/r1"})
	require.NoError(t, resourceScimAttributeMappingRead(d, config))
	return d.State()
}

// An imported default whose config matches it needs no change at all.
func TestScimAttributeMappingImportedDefaultWithMatchingConfigIsClean(t *testing.T) {
	fake := newFakeIdms(t)
	config, closeServer := fake.start()
	defer closeServer()

	state := importedDefault(t, config)
	assert.True(t, planIsClean(scimPlan(t, state, defaultDestConfig("email"), config)))
	assert.Empty(t, fake.posts)
}

// Changing an imported default is the in-place update the console sends when it edits one.
func TestScimAttributeMappingChangingImportedDefaultEditsItInPlace(t *testing.T) {
	fake := newFakeIdms(t)
	config, closeServer := fake.start()
	defer closeServer()

	state := importedDefault(t, config)
	cfg := defaultDestConfig("employeeIdentifier")
	state2, err := scimApply(t, state, cfg, config)
	require.NoError(t, err)

	require.Len(t, fake.posts, 1)
	assert.Equal(t, []interface{}{}, fake.posts[0]["deleteTranslationRuleObjectIds"])
	assert.Equal(t, []interface{}{}, fake.posts[0]["insertTranslationRule"])
	assert.Equal(t, "r1", fake.posts[0]["updateTranslationRule"].([]interface{})[0].(map[string]interface{})["id"])
	assert.Equal(t, testIdmsId+"/r1", state2.ID, "the default keeps its id")
	assert.Equal(t, "employeeIdentifier", state2.Attributes["source"])
	assert.NotNil(t, findScimRuleById(fake.rules, "r2"), "other defaults are untouched")
	assert.True(t, planIsClean(scimPlan(t, state2, cfg, config)))
}

// The flag is informational: a taken-over default keeps `default: true` through edits, is a
// managed mapping with a clean plan, and is destroyed by a real delete like any other rule.
func TestScimAttributeMappingTakenOverDefaultIsEditedAndDestroyedLikeAnyRule(t *testing.T) {
	fake := newFakeIdms(t)
	config, closeServer := fake.start()
	defer closeServer()

	state := createdMapping(t, config, defaultDestConfig("employeeIdentifier"))
	assert.Equal(t, testIdmsId+"/r1", state.ID)
	assert.Equal(t, true, findScimRuleById(fake.rules, "r1")["default"], "the flag stays through the edit")

	cfg2 := defaultDestConfig("description")
	state2, err := scimApply(t, state, cfg2, config)
	require.NoError(t, err)
	assert.Equal(t, state.ID, state2.ID)
	assert.True(t, planIsClean(scimPlan(t, state2, cfg2, config)))

	writes := len(fake.posts)
	_, err = resourceScimAttributeMapping().Apply(state2, &terraform.InstanceDiff{Destroy: true}, config)
	require.NoError(t, err)
	require.Len(t, fake.posts, writes+1, "the destroy is one delete")
	assert.Equal(t, []interface{}{"r1"}, fake.posts[writes]["deleteTranslationRuleObjectIds"])
	assert.Nil(t, findScimRuleById(fake.rules, "r1"), "the rule is gone")
}

// The new rule's id comes from the write response, so a look-alike rule listed at the same
// time (another run writing the same mapping) doesn't make the result ambiguous.
func TestScimAttributeMappingUsesTheIdFromTheWriteResponse(t *testing.T) {
	fake := newFakeIdms(t)
	fake.lookalike = true
	config, closeServer := fake.start()
	defer closeServer()

	state := createdMapping(t, config, mappingConfig(testGroupAttrSrc))
	assert.Equal(t, testIdmsId+"/n101", state.ID, "n101 is the rule the response named; n102 is the look-alike")
}

// With no body in the write response there is no id to read, so the new rule is found by
// matching the list. That is only unambiguous when exactly one rule matches.
func TestScimAttributeMappingWithoutResponseBodyFindsTheRuleInTheList(t *testing.T) {
	fake := newFakeIdms(t)
	fake.noWriteBody = true
	config, closeServer := fake.start()
	defer closeServer()

	cfg := mappingConfig(testGroupAttrSrc)
	state := createdMapping(t, config, cfg)
	assert.True(t, planIsClean(scimPlan(t, state, cfg, config)))

	fake2 := newFakeIdms(t)
	fake2.noWriteBody = true
	fake2.lookalike = true
	config2, closeServer2 := fake2.start()
	defer closeServer2()
	_, err := scimApply(t, nil, cfg, config2)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "2 new matching rules")
}
