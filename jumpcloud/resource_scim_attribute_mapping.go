package jumpcloud

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strings"
	"sync"

	jcapiv2 "github.com/TheJumpCloud/jcapi-go/v2"
	"github.com/hashicorp/terraform-plugin-sdk/helper/schema"
	"github.com/hashicorp/terraform-plugin-sdk/helper/validation"
)

// The only rule direction and resource type observed so far. EXPORT pushes
// from JumpCloud to the downstream application (SCIM); USER rules map a
// JumpCloud user to a downstream user attribute.
const (
	scimRuleDirection    = "EXPORT"
	scimRuleResourceType = "USER"
)

// idmsLocks serializes Create and Update per provisioning config (IDMS id) within this
// provider process. Terraform runs independent resources in parallel, and each is a
// list, check, write, read-back sequence over one shared rule list: without this, two
// mappings for the same destination could both pass the duplicate check, or each could
// mistake the other's new rule for its own. It cannot serialize separate Terraform runs.
var idmsLocks sync.Map // idms id -> *sync.Mutex

func lockIdms(idmsId string) (unlock func()) {
	m, _ := idmsLocks.LoadOrStore(idmsId, &sync.Mutex{})
	mu := m.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// resourceScimAttributeMapping manages one attribute mapping ("translation
// rule") on the Provisioning tab of a JumpCloud application that provisions
// over SCIM. It is built from captured browser requests against the console's
// IDMS API, not from documentation:
//
//	GET  /idms/{idms_id}/translation-rules       -> {"totalCount":N,"translationRules":[{id,...}]}
//	POST /idms/{idms_id}/bulk-translation-rules  -> {"insertTranslationRule":[...],
//	     "updateTranslationRule":[...], "deleteTranslationRuleObjectIds":[...],
//	     "resourceType":"USER"}
//
// The console has no in-place edit either: editing a mapping there sends one bulk
// POST that deletes the old rule id and inserts the replacement, with
// "updateTranslationRule" left empty, and the replacement gets a new id. Update does
// the same, so a change to source, source_type or applied_on is one request and the
// rule id changes; only idms_id and destination force a new resource. A default rule is
// edited the same way, so Create over a destination that has a connector default, and
// Update of an imported default, replace it. The write response lists the inserted rule
// with its id; when it doesn't (an empty body), the rules are re-listed and the new one is
// picked out. The server, not the caller, decides the `default` flag: an inserted rule
// that equals one of the connector's own comes back `default: true`.
func resourceScimAttributeMapping() *schema.Resource {
	return &schema.Resource{
		Description: "Manages one attribute mapping on the Provisioning (SCIM) tab of a " +
			"JumpCloud application, e.g. mapping a group's custom attribute to a " +
			"downstream user attribute. Built from captured browser requests against " +
			"the console's IDMS API -- not documented anywhere else.\n\n" +
			"Only the `USER` resource type is supported. A destination that has one of " +
			"the connector's own default mappings (`default: true` in the API) can be " +
			"taken over: creating a mapping for it replaces the default, as does " +
			"changing an imported default, because that is how the console edits one " +
			"too. Changing `source`, `source_type` or `applied_on` deletes the rule " +
			"and inserts its replacement in one request, as the console's edit does, " +
			"so the rule's id changes; changing `idms_id` or `destination` replaces " +
			"the resource. " +
			"Mapping changes may need a resync from the console before they reach " +
			"the downstream application; the console's resync endpoint is " +
			"rate-limited and is not called by this resource.",
		Create: resourceScimAttributeMappingCreate,
		Read:   resourceScimAttributeMappingRead,
		Update: resourceScimAttributeMappingUpdate,
		Delete: resourceScimAttributeMappingDelete,
		// An edit gives the rule a new id, so rule_id has to be planned as unknown;
		// otherwise the plan shows it unchanged and apply changes it.
		CustomizeDiff: func(d *schema.ResourceDiff, meta interface{}) error {
			if d.Id() != "" && (d.HasChange("source") || d.HasChange("source_type") || d.HasChange("applied_on")) {
				return d.SetNewComputed("rule_id")
			}
			return nil
		},
		Importer: &schema.ResourceImporter{
			State: schema.ImportStatePassthrough,
		},
		Schema: map[string]*schema.Schema{
			"idms_id": {
				Description: "The application's provisioning (IDMS) id: the id in the " +
					"`/api/v2/idms/<id>/...` requests the console makes from the " +
					"application's Provisioning tab. It is not the application id, and no " +
					"way to derive it from the application id has been found.",
				Type:     schema.TypeString,
				Required: true,
				ForceNew: true,
			},
			"destination": {
				Description: "The downstream (SCIM) attribute to set, e.g. " +
					"`urn:ietf:params:scim:schemas:extension:2.0:User.defaultRole`.",
				Type:     schema.TypeString,
				Required: true,
				ForceNew: true,
			},
			"source": {
				Description: "Where the value comes from. For `PATH`, a JumpCloud attribute " +
					"path such as `email` or `jcGroups.attributes.myAttribute` (a custom " +
					"attribute of the user's groups); for `CONSTANT`, the literal value; " +
					"for `EXPR`, an expression in JumpCloud's mapping language.",
				Type:     schema.TypeString,
				Required: true,
			},
			"source_type": {
				Description:  "`PATH`, `CONSTANT` or `EXPR`.",
				Type:         schema.TypeString,
				Required:     true,
				ValidateFunc: validation.StringInSlice([]string{"PATH", "CONSTANT", "EXPR"}, false),
			},
			"applied_on": {
				Description: "When the rule fires: any of `CREATE` and `UPDATE`. Defaults to " +
					"both, which is what the console sets. Omit it for the default: an " +
					"empty set is rejected, not treated as \"none\".",
				Type:     schema.TypeSet,
				Optional: true,
				Computed: true,
				// The SDK reports an empty set as unset, so an explicit `applied_on = []`
				// would silently become the default of both. Reject it instead.
				MinItems: 1,
				Elem: &schema.Schema{
					Type:         schema.TypeString,
					ValidateFunc: validation.StringInSlice([]string{"CREATE", "UPDATE"}, false),
				},
			},
			"rule_id": {
				Description: "The rule's own id, as used in the delete call. It changes when " +
					"the mapping is edited, because JumpCloud gives the replacement rule a new id.",
				Type:     schema.TypeString,
				Computed: true,
			},
		},
	}
}

// parseScimMappingId splits the resource id "<idms_id>/<rule_id>".
func parseScimMappingId(id string) (idmsId, ruleId string, err error) {
	parts := strings.Split(id, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", fmt.Errorf("unexpected id %q: expected <idms_id>/<rule_id>", id)
	}
	return parts[0], parts[1], nil
}

// idmsListTranslationRules lists a provisioning config's translation rules. It
// fails rather than return a list it can't vouch for: a rule missing from a
// truncated or malformed list would be mistaken for a deleted one (Read would drop it
// from state, Delete would report success without deleting). So the response must
// carry a numeric totalCount that equals the number of rule objects returned. An absent
// or null rule list is accepted only with a totalCount of 0.
func idmsListTranslationRules(basePath string, headers map[string]string, idmsId string) ([]map[string]interface{}, error) {
	raw, err := jcGetRaw(basePath, headers, "/idms/"+idmsId+"/translation-rules")
	if err != nil {
		return nil, err
	}

	total, ok := raw["totalCount"].(float64)
	if !ok || total != math.Trunc(total) || total < 0 {
		return nil, fmt.Errorf("translation rules list for %s has no valid numeric totalCount; unexpected response shape", idmsId)
	}

	var rules []map[string]interface{}
	if rawRules := raw["translationRules"]; rawRules != nil {
		list, ok := rawRules.([]interface{})
		if !ok {
			return nil, fmt.Errorf("translation rules list for %s: translationRules is not a list; unexpected response shape", idmsId)
		}
		for i, item := range list {
			rule, ok := item.(map[string]interface{})
			if !ok {
				return nil, fmt.Errorf("translation rules list for %s: entry %d is not an object; unexpected response shape", idmsId, i)
			}
			rules = append(rules, rule)
		}
	}
	if int(total) != len(rules) {
		return nil, fmt.Errorf("translation rules list for %s is incomplete (%d of %d returned); pagination isn't supported", idmsId, len(rules), int(total))
	}
	return rules, nil
}

// idmsWriteTranslationRules sends one bulk diff of rules to a provisioning config and returns
// the response, which is {"insertedTranslationRules":[...],"updatedTranslationRules":[],
// "deletedTranslationRuleObjectIds":[...]}, or nil for an empty body.
func idmsWriteTranslationRules(basePath string, headers map[string]string, idmsId string, insert []interface{}, deleteIds []string) (map[string]interface{}, error) {
	if insert == nil {
		insert = []interface{}{}
	}
	if deleteIds == nil {
		deleteIds = []string{}
	}
	body := map[string]interface{}{
		"deleteTranslationRuleObjectIds": deleteIds,
		"insertTranslationRule":          insert,
		"updateTranslationRule":          []interface{}{},
		"resourceType":                   scimRuleResourceType,
	}
	return jcWriteRaw(http.MethodPost, basePath, headers, "/idms/"+idmsId+"/bulk-translation-rules", body)
}

// scimInsertedRuleId returns the id of the one rule a write response reports as inserted, or
// "" when the response doesn't report any (an empty body). A response that reports something
// else is an error rather than a guess.
func scimInsertedRuleId(resp map[string]interface{}) (string, error) {
	raw := resp["insertedTranslationRules"]
	if raw == nil {
		return "", nil
	}
	list, ok := raw.([]interface{})
	if !ok {
		return "", errors.New("the response's insertedTranslationRules is not a list")
	}
	switch len(list) {
	case 0:
		return "", nil
	case 1:
		rule, _ := list[0].(map[string]interface{})
		if id := scimRuleString(rule, "id"); id != "" {
			return id, nil
		}
		return "", errors.New("the response's inserted rule has no id")
	default:
		return "", fmt.Errorf("the response lists %d inserted rules instead of one", len(list))
	}
}

func scimRuleString(rule map[string]interface{}, key string) string {
	return stringOr(rule[key], "")
}

func findScimRuleById(rules []map[string]interface{}, ruleId string) map[string]interface{} {
	for _, rule := range rules {
		if scimRuleString(rule, "id") == ruleId {
			return rule
		}
	}
	return nil
}

// scimRulesToReplace returns the rule ids a write for destination must delete: the rule
// being edited (oldRuleId, empty for a create) and, when it has no such rule, the one
// connector default for the destination that the new mapping takes over. The console
// edits a default the same way, by deleting it and inserting the replacement in one
// request, so taking one over is a replace, not something to refuse. Anything else that
// already maps the destination is refused: what the API does with two rules for one
// destination hasn't been observed.
func scimRulesToReplace(idmsId, destination, oldRuleId string, before []map[string]interface{}) ([]string, error) {
	var deletes []string
	var defaults []string
	oldFound := false
	for _, rule := range before {
		id := scimRuleString(rule, "id")
		switch {
		case oldRuleId != "" && id == oldRuleId:
			deletes = append(deletes, id)
			oldFound = true
		case scimRuleString(rule, "destination") != destination:
		case boolOr(rule["default"], false):
			defaults = append(defaults, id)
		case oldRuleId == "":
			return nil, fmt.Errorf("%s already has a mapping for %q (rule %s, source %q); remove it first, or import it with `terraform import <address> %s/%s`",
				idmsId, destination, id, scimRuleString(rule, "source"), idmsId, id)
		default:
			return nil, fmt.Errorf("%s has another mapping for %q (rule %s, source %q) besides this one; check the Provisioning tab and remove or import it first",
				idmsId, destination, id, scimRuleString(rule, "source"))
		}
	}
	if len(defaults) > 1 || (oldFound && len(defaults) > 0) {
		return nil, fmt.Errorf("%s has %d other connector default mappings for %q; this resource won't guess which to replace. Check the Provisioning tab", idmsId, len(defaults), destination)
	}
	return append(deletes, defaults...), nil
}

// scimWriteMapping writes one mapping as a single bulk request, deleting what it replaces,
// and returns the new rule's id. oldRuleId is the rule being edited, or empty to create.
// An edited rule that has since disappeared is simply created again.
//
// Nothing is trusted until a re-list confirms it: every deleted rule must be gone and the
// new rule must be listed. Its id comes from the write response. If the response carries
// none, it is the one rule whose id wasn't in the first list and that matches every field
// sent. Either way it is never picked by its default flag: the server sets that, and
// flagged a replacement `default: true` when it equalled the connector's own rule.
//
// The whole list, check, write, read-back sequence holds the per-IDMS lock.
func scimWriteMapping(config *jcapiv2.Configuration, idmsId, oldRuleId, destination, source, sourceType string, appliedOn []string) (string, error) {
	headers := config.DefaultHeader
	editing := oldRuleId != ""
	// After a failed edit Terraform state keeps the old rule, so say so.
	stateNote := ""
	if editing {
		stateNote = fmt.Sprintf(" Terraform state still has rule %s.", oldRuleId)
	}

	unlock := lockIdms(idmsId)
	defer unlock()

	before, err := idmsListTranslationRules(config.BasePath, headers, idmsId)
	if err != nil {
		return "", err
	}
	deletes, err := scimRulesToReplace(idmsId, destination, oldRuleId, before)
	if err != nil {
		return "", err
	}
	existing := map[string]bool{}
	for _, rule := range before {
		existing[scimRuleString(rule, "id")] = true
	}

	insert := []interface{}{map[string]interface{}{
		"appliedOn":    appliedOn,
		"destination":  destination,
		"direction":    scimRuleDirection,
		"source":       source,
		"sourceType":   sourceType,
		"resourceType": scimRuleResourceType,
	}}
	resp, err := idmsWriteTranslationRules(config.BasePath, headers, idmsId, insert, deletes)
	if err != nil {
		return "", err
	}
	insertedId, err := scimInsertedRuleId(resp)
	if err != nil {
		return "", fmt.Errorf("the mapping was sent, but %w.%s Check the Provisioning tab", err, stateNote)
	}

	after, err := idmsListTranslationRules(config.BasePath, headers, idmsId)
	if err != nil {
		return "", fmt.Errorf("the mapping was sent but couldn't be checked: %w.%s", err, stateNote)
	}
	for _, id := range deletes {
		if findScimRuleById(after, id) != nil {
			return "", fmt.Errorf("the mapping was sent but rule %s is still in %s.%s Check the Provisioning tab", id, idmsId, stateNote)
		}
	}
	matches := func(rule map[string]interface{}) bool {
		return scimRuleString(rule, "destination") == destination &&
			scimRuleString(rule, "source") == source &&
			scimRuleString(rule, "sourceType") == sourceType &&
			scimRuleString(rule, "direction") == scimRuleDirection &&
			sameStrings(stringSliceFromAny(rule["appliedOn"]), appliedOn)
	}
	if insertedId != "" {
		rule := findScimRuleById(after, insertedId)
		if rule == nil {
			return "", fmt.Errorf("the mapping was sent and rule %s was reported inserted, but it isn't in %s.%s Check the Provisioning tab", insertedId, idmsId, stateNote)
		}
		if !matches(rule) {
			return "", fmt.Errorf("the mapping was sent, but rule %s isn't stored as sent (destination %q, source %q, source type %q, applied on %v).%s Check the Provisioning tab",
				insertedId, scimRuleString(rule, "destination"), scimRuleString(rule, "source"), scimRuleString(rule, "sourceType"), stringSliceFromAny(rule["appliedOn"]), stateNote)
		}
		return insertedId, nil
	}
	var created []string
	for _, rule := range after {
		id := scimRuleString(rule, "id")
		if !existing[id] && matches(rule) {
			created = append(created, id)
		}
	}
	if len(created) != 1 {
		return "", fmt.Errorf("the mapping was sent, but %d new matching rules were found in %s instead of one.%s Check the Provisioning tab and import or remove the result", len(created), idmsId, stateNote)
	}
	return created[0], nil
}

func resourceScimAttributeMappingCreate(d *schema.ResourceData, meta interface{}) error {
	config := meta.(*jcapiv2.Configuration)

	idmsId := d.Get("idms_id").(string)
	appliedOn := []string{"CREATE", "UPDATE"}
	if v, ok := d.GetOk("applied_on"); ok {
		appliedOn = setToStrings(v.(*schema.Set))
	}

	ruleId, err := scimWriteMapping(config, idmsId, "", d.Get("destination").(string),
		d.Get("source").(string), d.Get("source_type").(string), appliedOn)
	if err != nil {
		return err
	}
	d.SetId(idmsId + "/" + ruleId)
	return resourceScimAttributeMappingRead(d, meta)
}

func resourceScimAttributeMappingRead(d *schema.ResourceData, meta interface{}) error {
	config := meta.(*jcapiv2.Configuration)
	headers := config.DefaultHeader

	idmsId, ruleId, err := parseScimMappingId(d.Id())
	if err != nil {
		return err
	}

	rules, err := idmsListTranslationRules(config.BasePath, headers, idmsId)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			d.SetId("")
			return nil
		}
		return err
	}
	rule := findScimRuleById(rules, ruleId)
	if rule == nil {
		d.SetId("")
		return nil
	}
	for k, v := range map[string]interface{}{
		"idms_id":     idmsId,
		"rule_id":     ruleId,
		"destination": scimRuleString(rule, "destination"),
		"source":      scimRuleString(rule, "source"),
		"source_type": scimRuleString(rule, "sourceType"),
		"applied_on":  stringSliceFromAny(rule["appliedOn"]),
	} {
		if err := d.Set(k, v); err != nil {
			return err
		}
	}
	return nil
}

// resourceScimAttributeMappingUpdate edits a mapping the way the console does: one bulk
// request that deletes the old rule and inserts its replacement. The replacement has a
// new id, so the resource id changes.
//
// It runs in partial mode: a failed Update otherwise saves the planned values, and the
// next plan would come back clean over a rule JumpCloud never changed. The state moves to
// the new id only once scimWriteMapping has confirmed the result; every earlier error
// keeps the old id and values, so the change shows up in the next plan again.
func resourceScimAttributeMappingUpdate(d *schema.ResourceData, meta interface{}) error {
	config := meta.(*jcapiv2.Configuration)

	d.Partial(true)

	idmsId, oldRuleId, err := parseScimMappingId(d.Id())
	if err != nil {
		return err
	}
	appliedOn := []string{"CREATE", "UPDATE"}
	if v, ok := d.GetOk("applied_on"); ok {
		appliedOn = setToStrings(v.(*schema.Set))
	}

	ruleId, err := scimWriteMapping(config, idmsId, oldRuleId, d.Get("destination").(string),
		d.Get("source").(string), d.Get("source_type").(string), appliedOn)
	if err != nil {
		return err
	}
	d.SetId(idmsId + "/" + ruleId)
	d.Partial(false)
	return resourceScimAttributeMappingRead(d, meta)
}

func resourceScimAttributeMappingDelete(d *schema.ResourceData, meta interface{}) error {
	config := meta.(*jcapiv2.Configuration)
	headers := config.DefaultHeader

	idmsId, ruleId, err := parseScimMappingId(d.Id())
	if err != nil {
		return err
	}

	// Don't send a delete for a rule that's already gone; what the API does
	// with an unknown id hasn't been observed.
	rules, err := idmsListTranslationRules(config.BasePath, headers, idmsId)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		return err
	}
	if findScimRuleById(rules, ruleId) == nil {
		return nil
	}
	// The `default` flag is not a restriction, so it is not checked here: the server sets it
	// itself (a rule that equals one of the connector's own is flagged default whoever
	// inserted it, as a mapping reverted to the connector's values was), and the console
	// deletes default rules when it edits them. A rule flagged default is deleted like any other.
	_, err = idmsWriteTranslationRules(config.BasePath, headers, idmsId, nil, []string{ruleId})
	return err
}

// sameStrings reports whether a and b hold the same values, ignoring order.
func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	x, y := append([]string(nil), a...), append([]string(nil), b...)
	sort.Strings(x)
	sort.Strings(y)
	for i := range x {
		if x[i] != y[i] {
			return false
		}
	}
	return true
}

func setToStrings(s *schema.Set) []string {
	out := make([]string, 0, s.Len())
	for _, v := range s.List() {
		out = append(out, v.(string))
	}
	sort.Strings(out)
	return out
}
