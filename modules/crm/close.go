package crm

import (
	"slices"

	"github.com/spf13/cast"
	"hanzo.ai/base/core"
	"hanzo.ai/base/modules"
)

func init() {
	core.AppMigrations.Register(closeOpenRules, nil, "1790000300_crm_rules_are_roles.go")
}

// closeOpenRules gives an installed CRM the module's rules wherever it still
// holds one the module shipped earlier, the same ones a reinstall would replace.
// A Base applies it when it is next opened, so no organization stays open until
// somebody installs the module again. It changes rules only: no collection,
// field or record is made or removed, and a rule an organization wrote is kept.
//
// A rule that cannot be applied, because the organization changed a field it
// reads, locks that operation instead, and is logged: closed rather than open,
// and the Base still opens.
func closeOpenRules(app core.App) error {
	// Only a Base that installed the CRM: these two are its own, and no
	// application's "notes" or "people" is mistaken for it.
	for _, name := range []string{"opportunities", "activities"} {
		if c, err := app.FindCollectionByNameOrId(name); err != nil || c.Fields.GetByName("created_by") == nil {
			return nil
		}
	}

	m, _ := modules.Get(Name)
	for _, doc := range m.Collections {
		name := cast.ToString(doc["name"])
		c, err := app.FindCollectionByNameOrId(name)
		if err != nil || !c.IsBase() || c.Fields.GetByName("created_by") == nil {
			continue
		}
		replaces := cast.ToStringMap(doc["replaces"])

		var changed []**string
		for rule, have := range map[string]**string{
			"listRule": &c.ListRule, "viewRule": &c.ViewRule, "createRule": &c.CreateRule,
			"updateRule": &c.UpdateRule, "deleteRule": &c.DeleteRule,
		} {
			want, ok := doc[rule].(string)
			if ok && *have != nil && slices.Contains(cast.ToStringSlice(replaces[rule]), **have) {
				*have = &want
				changed = append(changed, have)
			}
		}
		if len(changed) == 0 {
			continue
		}

		if err := app.Save(c); err != nil {
			app.Logger().Error("crm: a rule could not be applied; its operations are locked", "collection", name, "error", err)
			if err := lockUnapplied(app, c, changed); err != nil {
				return err
			}
		}
	}

	return nil
}

// lockUnapplied saves c's new rules one at a time, locking each that the
// collection cannot hold.
func lockUnapplied(app core.App, c *core.Collection, changed []**string) error {
	wanted := make([]*string, len(changed))
	for i, rule := range changed {
		wanted[i], *rule = *rule, nil
	}
	if err := app.Save(c); err != nil {
		return err
	}
	for i, rule := range changed {
		*rule = wanted[i]
		if err := app.Save(c); err != nil {
			*rule = nil
		}
	}
	return nil
}
