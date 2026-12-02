package jumpcloud

import (
	"testing"

	"github.com/hashicorp/terraform-plugin-sdk/terraform"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests drive the resource through the SDK's plan and apply path (Diff, then Apply)
// rather than calling Update on a hand-built ResourceData, so they cover CustomizeDiff and
// what state is saved when an apply fails.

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

// An edit is one request that deletes the old rule and inserts the replacement, as the
// console's edit does. The rule gets a new id, the state follows it, and the next plan is clean.
func TestScimAttributeMappingUpdateReplacesRuleInOneRequest(t *testing.T) {
	fake := newFakeIdms(t)
	config, closeServer := fake.start()
	defer closeServer()

	cfg1 := mappingConfig(testGroupAttrSrc)
	state := createdMapping(t, config, cfg1)
	oldId := state.ID
	oldRuleId := state.Attributes["rule_id"]
	require.Len(t, fake.posts, 1)

	cfg2 := mappingConfig("jcGroups.attributes.other")
	diff := scimPlan(t, state, cfg2, config)
	require.NotNil(t, diff)
	assert.False(t, diff.RequiresNew(), "a source change edits in place, not by replacing the resource")
	require.Contains(t, diff.Attributes, "rule_id")
	assert.True(t, diff.Attributes["rule_id"].NewComputed, "the plan must say rule_id will change")

	state2, err := scimApply(t, state, cfg2, config)
	require.NoError(t, err)

	require.Len(t, fake.posts, 2, "the edit must be a single write")
	post := fake.posts[1]
	assert.Equal(t, []interface{}{oldRuleId}, post["deleteTranslationRuleObjectIds"])
	insert := post["insertTranslationRule"].([]interface{})
	require.Len(t, insert, 1)
	assert.Equal(t, "jcGroups.attributes.other", insert[0].(map[string]interface{})["source"])
	assert.Equal(t, []interface{}{}, post["updateTranslationRule"])

	assert.NotEqual(t, oldId, state2.ID)
	assert.Equal(t, "jcGroups.attributes.other", state2.Attributes["source"])
	assert.Equal(t, testIdmsId+"/"+state2.Attributes["rule_id"], state2.ID)
	assert.Equal(t, []string{state2.Attributes["rule_id"]}, nonDefaultRuleIds(fake), "exactly one rule, the new one")
	assert.True(t, planIsClean(scimPlan(t, state2, cfg2, config)), "the next plan must be clean")
}

func TestScimAttributeMappingUpdateChangesAppliedOn(t *testing.T) {
	fake := newFakeIdms(t)
	config, closeServer := fake.start()
	defer closeServer()

	state := createdMapping(t, config, mappingConfig(testGroupAttrSrc))
	cfg2 := mappingConfig(testGroupAttrSrc, "UPDATE")

	state2, err := scimApply(t, state, cfg2, config)
	require.NoError(t, err)

	assert.NotEqual(t, state.ID, state2.ID)
	assert.Equal(t, "1", state2.Attributes["applied_on.#"])
	for _, rule := range fake.rules {
		if rule["id"] == state2.Attributes["rule_id"] {
			assert.Equal(t, []interface{}{"UPDATE"}, rule["appliedOn"])
		}
	}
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

// A failed edit must leave the old id and values in state, so the next plan still shows
// the change. Saving the planned values would hide a rule JumpCloud never changed.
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
			name:    "the old rule is still there afterwards",
			cfg:     mappingConfig("jcGroups.attributes.other"),
			prepare: func(f *fakeIdms) { f.ignoreDeletes = true },
			wantErr: "is still in",
		},
		{
			name:    "the old rule is gone but the new one is not listed",
			cfg:     mappingConfig("jcGroups.attributes.other"),
			prepare: func(f *fakeIdms) { f.dropAdds = true },
			wantErr: "0 new matching rules",
		},
		{
			name:    "the new rule comes back with different applied_on",
			cfg:     mappingConfig(testGroupAttrSrc, "UPDATE"),
			prepare: func(f *fakeIdms) { f.forceAppliedOn = []interface{}{"CREATE", "UPDATE"} },
			wantErr: "0 new matching rules",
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
			assert.Equal(t, state.ID, after.ID, "state must keep the old rule id")
			assert.Equal(t, testGroupAttrSrc, after.Attributes["source"], "state must keep the old source")
			assert.False(t, planIsClean(scimPlan(t, after, tc.cfg, config)), "the change must still show in the next plan")
		})
	}
}

// Refusals happen before anything is written.
func TestScimAttributeMappingUpdateRefusesWithoutWriting(t *testing.T) {
	cases := []struct {
		name    string
		prepare func(f *fakeIdms, ruleId string)
		wantErr string
	}{
		{
			name: "another rule already has the destination",
			prepare: func(f *fakeIdms, _ string) {
				f.rules = append(f.rules, map[string]interface{}{
					"id": "x9", "source": "email", "destination": testDefaultRole, "sourceType": "PATH",
					"default": false, "direction": "EXPORT", "appliedOn": []interface{}{"CREATE", "UPDATE"},
				})
			},
			wantErr: "has another mapping",
		},
		{
			name: "a connector default also has the destination",
			prepare: func(f *fakeIdms, _ string) {
				f.rules = append(f.rules, map[string]interface{}{
					"id": "x9", "source": "email", "destination": testDefaultRole, "sourceType": "PATH",
					"default": true, "direction": "EXPORT", "appliedOn": []interface{}{"CREATE", "UPDATE"},
				})
			},
			wantErr: "won't guess which to replace",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeIdms(t)
			config, closeServer := fake.start()
			defer closeServer()
			state := createdMapping(t, config, mappingConfig(testGroupAttrSrc))
			tc.prepare(fake, state.Attributes["rule_id"])
			writes := len(fake.posts)

			after, err := scimApply(t, state, mappingConfig("jcGroups.attributes.other"), config)

			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
			assert.Len(t, fake.posts, writes, "no write should be sent")
			assert.Equal(t, state.ID, after.ID)
			assert.Equal(t, testGroupAttrSrc, after.Attributes["source"])
		})
	}
}

// A rule deleted on the JumpCloud side between refresh and apply is just a new rule: one
// insert, nothing to delete.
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
	assert.Equal(t, []interface{}{}, fake.posts[writes]["deleteTranslationRuleObjectIds"], "there is nothing to delete")
	assert.Len(t, fake.posts[writes]["insertTranslationRule"], 1)
	assert.NotEqual(t, state.ID, state2.ID)
	assert.Equal(t, "jcGroups.attributes.other", state2.Attributes["source"])
	assert.Equal(t, []string{state2.Attributes["rule_id"]}, nonDefaultRuleIds(fake))
	assert.True(t, planIsClean(scimPlan(t, state2, cfg2, config)))
}

// A refresh that finds the rule gone drops it from state, so the next plan is a create.
func TestScimAttributeMappingRuleDeletedOnJumpCloudSideIsPlannedAsCreate(t *testing.T) {
	fake := newFakeIdms(t)
	config, closeServer := fake.start()
	defer closeServer()
	state := createdMapping(t, config, mappingConfig(testGroupAttrSrc))
	fake.rules = fake.rules[:2]

	d := resourceScimAttributeMapping().Data(state)
	require.NoError(t, resourceScimAttributeMappingRead(d, config))
	assert.Empty(t, d.Id(), "a rule that is gone must leave state")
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
	cfg := map[string]interface{}{
		"idms_id": testIdmsId, "destination": "userName", "source": "email", "source_type": "PATH",
	}
	assert.True(t, planIsClean(scimPlan(t, state, cfg, config)))
	assert.Empty(t, fake.posts)
}

// Changing an imported default is the same delete+insert the console sends when it edits one.
func TestScimAttributeMappingChangingImportedDefaultReplacesIt(t *testing.T) {
	fake := newFakeIdms(t)
	config, closeServer := fake.start()
	defer closeServer()

	state := importedDefault(t, config)
	cfg := map[string]interface{}{
		"idms_id": testIdmsId, "destination": "userName", "source": "employeeIdentifier", "source_type": "PATH",
	}
	state2, err := scimApply(t, state, cfg, config)
	require.NoError(t, err)

	require.Len(t, fake.posts, 1)
	assert.Equal(t, []interface{}{"r1"}, fake.posts[0]["deleteTranslationRuleObjectIds"])
	assert.Len(t, fake.posts[0]["insertTranslationRule"], 1)
	assert.NotEqual(t, testIdmsId+"/r1", state2.ID)
	assert.Equal(t, "employeeIdentifier", state2.Attributes["source"])
	assert.NotNil(t, findScimRuleById(fake.rules, "r2"), "other defaults are untouched")
	assert.True(t, planIsClean(scimPlan(t, state2, cfg, config)))
}
