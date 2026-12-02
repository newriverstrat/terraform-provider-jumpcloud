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
			wantErr: "isn't stored as sent",
		},
		{
			name: "no response body, and the new rule is listed with different applied_on",
			cfg:  mappingConfig(testGroupAttrSrc, "UPDATE"),
			prepare: func(f *fakeIdms) {
				f.noWriteBody = true
				f.forceAppliedOn = []interface{}{"CREATE", "UPDATE"}
			},
			wantErr: "0 new matching rules",
		},
		{
			name:    "the response reports an inserted rule that is not listed",
			cfg:     mappingConfig("jcGroups.attributes.other"),
			prepare: func(f *fakeIdms) { f.bodyOnlyAdds = true },
			wantErr: "but it isn't in",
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

func defaultDestConfig(source string) map[string]interface{} {
	return map[string]interface{}{"idms_id": testIdmsId, "destination": "userName", "source": source, "source_type": "PATH"}
}

// The server sets `default` itself. Taking over a connector default and then changing the mapping
// back to the connector's own values gives a rule it flags default; that is still a managed
// mapping (clean plan), and destroying it deletes the rule like any other.
func TestScimAttributeMappingRevertedToConnectorValuesIsFlaggedDefaultAndStillManaged(t *testing.T) {
	fake := newFakeIdms(t)
	config, closeServer := fake.start()
	defer closeServer()

	state := createdMapping(t, config, defaultDestConfig("employeeIdentifier"))
	assert.Equal(t, []string{state.Attributes["rule_id"]}, nonDefaultRuleIds(fake), "a changed mapping is not a default")

	cfg2 := defaultDestConfig("email")
	state2, err := scimApply(t, state, cfg2, config)
	require.NoError(t, err)

	reverted := findScimRuleById(fake.rules, state2.Attributes["rule_id"])
	require.NotNil(t, reverted)
	assert.Equal(t, true, reverted["default"], "the server flags a rule equal to the connector's as default")
	assert.True(t, planIsClean(scimPlan(t, state2, cfg2, config)))

	writes := len(fake.posts)
	_, err = resourceScimAttributeMapping().Apply(state2, &terraform.InstanceDiff{Destroy: true}, config)
	require.NoError(t, err)
	require.Len(t, fake.posts, writes+1, "the destroy is one delete")
	assert.Equal(t, []interface{}{state2.Attributes["rule_id"]}, fake.posts[writes]["deleteTranslationRuleObjectIds"])
	assert.Nil(t, findScimRuleById(fake.rules, state2.Attributes["rule_id"]), "the rule is gone")
}

// Taking over a default with the connector's own values is a replace that comes back flagged default.
func TestScimAttributeMappingCreateWithConnectorValuesIsStillManaged(t *testing.T) {
	fake := newFakeIdms(t)
	config, closeServer := fake.start()
	defer closeServer()

	cfg := defaultDestConfig("email")
	state := createdMapping(t, config, cfg)

	assert.NotEqual(t, testIdmsId+"/r1", state.ID)
	assert.Equal(t, true, findScimRuleById(fake.rules, state.Attributes["rule_id"])["default"])
	assert.Nil(t, findScimRuleById(fake.rules, "r1"))
	assert.True(t, planIsClean(scimPlan(t, state, cfg, config)))
}

// The new rule's id comes from the write response, so a look-alike rule listed at the same time
// (another run writing the same mapping) doesn't make the result ambiguous.
func TestScimAttributeMappingUsesTheIdFromTheWriteResponse(t *testing.T) {
	fake := newFakeIdms(t)
	fake.lookalike = true
	config, closeServer := fake.start()
	defer closeServer()

	state := createdMapping(t, config, mappingConfig(testGroupAttrSrc))
	assert.Equal(t, testIdmsId+"/n101", state.ID, "n101 is the rule the response named; n102 is the look-alike")

	// The look-alike is a second rule for the destination, which an edit refuses; clear it
	// so the edit below shows the same thing for Update.
	require.NotNil(t, findScimRuleById(fake.rules, "n102"))
	_, err := scimApply(t, state, mappingConfig("jcGroups.attributes.other"), config)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "has another mapping")
	var kept []map[string]interface{}
	for _, rule := range fake.rules {
		if rule["id"] != "n102" {
			kept = append(kept, rule)
		}
	}
	fake.rules = kept

	state2, err := scimApply(t, state, mappingConfig("jcGroups.attributes.other"), config)
	require.NoError(t, err)
	assert.Equal(t, testIdmsId+"/n103", state2.ID, "n103 is the rule the response named; n104 is the look-alike")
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
	cfg2 := mappingConfig("jcGroups.attributes.other")
	state2, err := scimApply(t, state, cfg2, config)
	require.NoError(t, err)
	assert.NotEqual(t, state.ID, state2.ID)
	assert.True(t, planIsClean(scimPlan(t, state2, cfg2, config)))

	fake.lookalike = true
	_, err = scimApply(t, state2, mappingConfig("jcGroups.attributes.third"), config)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "2 new matching rules")
}
