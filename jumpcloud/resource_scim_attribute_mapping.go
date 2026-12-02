package jumpcloud

import (
	"errors"
	"fmt"
	"log"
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
// The console edits a mapping in one of two captured ways. Changing the source, with the
// destination staying put, is an in-place update that keeps the rule's id:
//
//	"updateTranslationRule":[{"id":"<rule id>","translationRule":{"appliedOn":[...],
//	     "destination":"...","source":"...","sourceType":"..."}}]
//
// Changing the destination deletes the rule and inserts a new one in one request. Update
// does the first, so changing source, source_type or applied_on is one request and the rule
// keeps its id; changing idms_id or destination forces a new resource. A connector default
// is a rule like any other, so Create for a destination that has one edits it in place and
// takes over its id, which is also what importing it and then changing it does. The write
// response lists inserted rules with their ids; when it has no body, the rules are
// re-listed and the new one is picked out. The `default` flag is set by the server and is
// informational: a rule keeps it across edits, so it is never used to pick or reject a rule.
func resourceScimAttributeMapping() *schema.Resource {
	return &schema.Resource{
		Description: "Manages one attribute mapping on the Provisioning (SCIM) tab of a " +
			"JumpCloud application, e.g. mapping a group's custom attribute to a " +
			"downstream user attribute. Built from captured browser requests against " +
			"the console's IDMS API -- not documented anywhere else.\n\n" +
			"Only the `USER` resource type is supported. A destination that has one of " +
			"the connector's own default mappings (`default: true` in the API, an " +
			"informational flag) can be taken over: creating a mapping for it edits that " +
			"rule in place, as does importing it and changing it. Changing `source`, " +
			"`source_type` or `applied_on` edits the rule in place with one request and " +
			"keeps its id; changing `idms_id` or `destination` replaces the resource. " +
			"Mapping changes may need a resync from the console before they reach " +
			"the downstream application; the console's resync endpoint is " +
			"rate-limited and is not called by this resource.",
		Create: resourceScimAttributeMappingCreate,
		Read:   resourceScimAttributeMappingRead,
		Update: resourceScimAttributeMappingUpdate,
		Delete: resourceScimAttributeMappingDelete,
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
				Description: "The rule's own id, as used in the update and delete calls.",
				Type:        schema.TypeString,
				Computed:    true,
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
// the response, which is {"insertedTranslationRules":[...],"updatedTranslationRules":[...],
// "deletedTranslationRuleObjectIds":[...]}, or nil for an empty body.
func idmsWriteTranslationRules(basePath string, headers map[string]string, idmsId string, insert, update []interface{}, deleteIds []string) (map[string]interface{}, error) {
	if insert == nil {
		insert = []interface{}{}
	}
	if update == nil {
		update = []interface{}{}
	}
	if deleteIds == nil {
		deleteIds = []string{}
	}
	body := map[string]interface{}{
		"deleteTranslationRuleObjectIds": deleteIds,
		"insertTranslationRule":          insert,
		"updateTranslationRule":          update,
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

// scimOtherRuleFor returns a rule other than exceptId that maps destination, or nil.
func scimOtherRuleFor(rules []map[string]interface{}, destination, exceptId string) map[string]interface{} {
	for _, rule := range rules {
		if scimRuleString(rule, "id") != exceptId && scimRuleString(rule, "destination") == destination {
			return rule
		}
	}
	return nil
}

// scimUpdateEntry is one updateTranslationRule item as the console sends it when a mapping's
// source is edited: the rule id and the four editable fields, nothing else.
func scimUpdateEntry(ruleId, destination, source, sourceType string, appliedOn []string) map[string]interface{} {
	return map[string]interface{}{
		"id": ruleId,
		"translationRule": map[string]interface{}{
			"appliedOn":   appliedOn,
			"destination": destination,
			"source":      source,
			"sourceType":  sourceType,
		},
	}
}

// scimRuleMatches reports whether a listed rule is stored as the given mapping.
func scimRuleMatches(rule map[string]interface{}, destination, source, sourceType string, appliedOn []string) bool {
	return scimRuleString(rule, "destination") == destination &&
		scimRuleString(rule, "source") == source &&
		scimRuleString(rule, "sourceType") == sourceType &&
		scimRuleString(rule, "direction") == scimRuleDirection &&
		sameStrings(stringSliceFromAny(rule["appliedOn"]), appliedOn)
}

// scimEditRuleInPlace edits an existing rule to the requested values with one
// updateTranslationRule write, as the console does, and keeps its id. It writes nothing if
// the rule already has them. Nothing is trusted until a re-list shows the rule, under the
// same id, stored as sent. The caller holds the per-IDMS lock.
func scimEditRuleInPlace(config *jcapiv2.Configuration, idmsId string, rule map[string]interface{}, destination, source, sourceType string, appliedOn []string) error {
	headers := config.DefaultHeader
	ruleId := scimRuleString(rule, "id")
	if scimRuleMatches(rule, destination, source, sourceType, appliedOn) {
		return nil
	}

	update := []interface{}{scimUpdateEntry(ruleId, destination, source, sourceType, appliedOn)}
	if _, err := idmsWriteTranslationRules(config.BasePath, headers, idmsId, nil, update, nil); err != nil {
		return err
	}
	after, err := idmsListTranslationRules(config.BasePath, headers, idmsId)
	if err != nil {
		return fmt.Errorf("the edit of rule %s was sent but couldn't be checked: %w", ruleId, err)
	}
	got := findScimRuleById(after, ruleId)
	if got == nil {
		return fmt.Errorf("the edit of rule %s was sent but the rule is no longer in %s; check the Provisioning tab", ruleId, idmsId)
	}
	if !scimRuleMatches(got, destination, source, sourceType, appliedOn) {
		return fmt.Errorf("the edit of rule %s was sent, but it isn't stored as sent (destination %q, source %q, source type %q, applied on %v); check the Provisioning tab",
			ruleId, scimRuleString(got, "destination"), scimRuleString(got, "source"), scimRuleString(got, "sourceType"), stringSliceFromAny(got["appliedOn"]))
	}
	return nil
}

// scimCreateRule makes a mapping exist for a destination and returns its rule id. before is
// the current rule list, and the caller holds the per-IDMS lock.
//
// A destination that already has a connector default (a rule flagged `default: true`, an
// informational flag) takes that rule over: it is edited in place, as the console edits
// one, and its id is the mapping's. Anything else that already maps the destination is
// refused, and so is more than one default: what the API does with two rules for one
// destination hasn't been observed, and this won't guess which to edit.
//
// Otherwise one rule is inserted. Its id comes from the write response. If the response
// has no body it is the one rule whose id wasn't in the first list and that matches every
// field sent. Either way it must be listed, stored as sent.
func scimCreateRule(config *jcapiv2.Configuration, idmsId string, before []map[string]interface{}, destination, source, sourceType string, appliedOn []string) (string, error) {
	headers := config.DefaultHeader

	var defaults []map[string]interface{}
	for _, rule := range before {
		if scimRuleString(rule, "destination") != destination {
			continue
		}
		if !boolOr(rule["default"], false) {
			id := scimRuleString(rule, "id")
			return "", fmt.Errorf("%s already has a mapping for %q (rule %s, source %q); remove it first, or import it with `terraform import <address> %s/%s`",
				idmsId, destination, id, scimRuleString(rule, "source"), idmsId, id)
		}
		defaults = append(defaults, rule)
	}
	switch len(defaults) {
	case 0:
	case 1:
		return scimRuleString(defaults[0], "id"), scimEditRuleInPlace(config, idmsId, defaults[0], destination, source, sourceType, appliedOn)
	default:
		return "", fmt.Errorf("%s has %d connector default mappings for %q; this resource won't guess which to edit. Check the Provisioning tab", idmsId, len(defaults), destination)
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
	resp, err := idmsWriteTranslationRules(config.BasePath, headers, idmsId, insert, nil, nil)
	if err != nil {
		return "", err
	}
	insertedId, err := scimInsertedRuleId(resp)
	if err != nil {
		return "", fmt.Errorf("the mapping was sent, but %w; check the Provisioning tab", err)
	}
	after, err := idmsListTranslationRules(config.BasePath, headers, idmsId)
	if err != nil {
		return "", fmt.Errorf("the mapping was sent but couldn't be checked: %w", err)
	}

	if insertedId != "" {
		rule := findScimRuleById(after, insertedId)
		if rule == nil {
			return "", fmt.Errorf("the mapping was sent and rule %s was reported inserted, but it isn't in %s; check the Provisioning tab", insertedId, idmsId)
		}
		if !scimRuleMatches(rule, destination, source, sourceType, appliedOn) {
			return "", fmt.Errorf("the mapping was sent, but rule %s isn't stored as sent (destination %q, source %q, source type %q, applied on %v); check the Provisioning tab",
				insertedId, scimRuleString(rule, "destination"), scimRuleString(rule, "source"), scimRuleString(rule, "sourceType"), stringSliceFromAny(rule["appliedOn"]))
		}
		return insertedId, nil
	}
	var created []string
	for _, rule := range after {
		id := scimRuleString(rule, "id")
		if !existing[id] && scimRuleMatches(rule, destination, source, sourceType, appliedOn) {
			created = append(created, id)
		}
	}
	if len(created) != 1 {
		return "", fmt.Errorf("the mapping was sent, but %d new matching rules were found in %s instead of one; check the Provisioning tab and import or remove the result", len(created), idmsId)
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

	// Hold the lock across the whole list, check, write and read-back sequence.
	unlock := lockIdms(idmsId)
	defer unlock()

	before, err := idmsListTranslationRules(config.BasePath, config.DefaultHeader, idmsId)
	if err != nil {
		return err
	}
	ruleId, err := scimCreateRule(config, idmsId, before, d.Get("destination").(string),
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

// resourceScimAttributeMappingUpdate edits a mapping in place, as the console edits a source:
// one updateTranslationRule write, and the rule keeps its id. destination and idms_id force
// a new resource, so after a refresh only source, source_type and applied_on get here. With
// stale state a changed destination can get here too, and the edit moves the rule back to the
// configured one.
//
// It runs in partial mode: a failed Update otherwise saves the planned values, and the next
// plan would come back clean over a rule JumpCloud never changed. The state takes the new
// values only once a re-list has confirmed them; every earlier error keeps the old values,
// so the change shows up in the next plan again.
//
// A rule that was deleted in JumpCloud since the last refresh is just a new rule: it is
// created again, which is the one case where the id changes.
func resourceScimAttributeMappingUpdate(d *schema.ResourceData, meta interface{}) error {
	config := meta.(*jcapiv2.Configuration)

	d.Partial(true)

	idmsId, oldRuleId, err := parseScimMappingId(d.Id())
	if err != nil {
		return err
	}
	destination := d.Get("destination").(string)
	source := d.Get("source").(string)
	sourceType := d.Get("source_type").(string)
	appliedOn := []string{"CREATE", "UPDATE"}
	if v, ok := d.GetOk("applied_on"); ok {
		appliedOn = setToStrings(v.(*schema.Set))
	}

	unlock := lockIdms(idmsId)
	defer unlock()

	before, err := idmsListTranslationRules(config.BasePath, config.DefaultHeader, idmsId)
	if err != nil {
		return err
	}
	ruleId := oldRuleId
	rule := findScimRuleById(before, oldRuleId)
	switch {
	case rule == nil:
		ruleId, err = scimCreateRule(config, idmsId, before, destination, source, sourceType, appliedOn)
	default:
		// The update call carries the destination, so if the rule's destination was changed
		// outside Terraform (state wasn't refreshed, or it changed since), the edit sends the
		// configured one and moves the rule back: the configuration is the source of truth.
		// The one thing it won't do is move it onto a destination another rule already maps.
		if got := scimRuleString(rule, "destination"); got != destination {
			if holder := scimOtherRuleFor(before, destination, oldRuleId); holder != nil {
				err = fmt.Errorf("rule %s was moved to %q outside Terraform, and rule %s now maps %q, so moving it back would give %q two rules; check the Provisioning tab",
					oldRuleId, got, scimRuleString(holder, "id"), destination, destination)
				break
			}
			log.Printf("[WARN] scim mapping %s: rule %s maps %q, not the configured %q (changed outside Terraform); moving it back", d.Id(), oldRuleId, got, destination)
		}
		err = scimEditRuleInPlace(config, idmsId, rule, destination, source, sourceType, appliedOn)
	}
	if err != nil {
		return fmt.Errorf("%w; Terraform state still has rule %s with its old values", err, oldRuleId)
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
	// The `default` flag is not a restriction, so it isn't checked here: the server sets it, a
	// rule keeps it across edits, and a rule flagged default is deleted like any other.
	_, err = idmsWriteTranslationRules(config.BasePath, headers, idmsId, nil, nil, []string{ruleId})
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
