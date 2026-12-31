package crm_test

import (
	"testing"

	"hanzo.ai/base/core"
	"hanzo.ai/base/modules"
	"hanzo.ai/base/modules/crm"
	"hanzo.ai/base/tests"
	"hanzo.ai/base/tools/types"
)

// migration is the name the CRM's rule upgrade is recorded under.
const migration = "1790000300_crm_rules_are_roles.go"

// openAgain is what a Base does each time it is opened after the upgrade ships:
// it applies the migrations it has not recorded.
func openAgain(t *testing.T, app *tests.TestApp) {
	t.Helper()
	if _, err := app.NonconcurrentDB().NewQuery("DELETE FROM {{_migrations}} WHERE [[file]] = '" + migration + "'").Execute(); err != nil {
		t.Fatal(err)
	}
	if err := app.RunAllMigrations(); err != nil {
		t.Fatalf("open: %v", err)
	}
}

// opened gives every CRM collection the rules it first shipped with: the first
// each rule's `replaces` lists.
func opened(t *testing.T, app *tests.TestApp) {
	t.Helper()
	m, ok := modules.Get(crm.Name)
	if !ok {
		t.Fatal("no crm module")
	}
	for _, doc := range m.Collections {
		c := mustCollection(t, app, doc["name"].(string))
		replaces, _ := doc["replaces"].(map[string]any)
		for rule, have := range map[string]**string{"listRule": &c.ListRule, "viewRule": &c.ViewRule,
			"createRule": &c.CreateRule, "updateRule": &c.UpdateRule, "deleteRule": &c.DeleteRule} {
			if old, ok := replaces[rule].([]any); ok {
				*have = types.Pointer(old[0].(string))
			}
		}
		if err := app.Save(c); err != nil {
			t.Fatal(err)
		}
	}
}

// current is the module's rules, by collection, as a fresh install has them.
func current(t *testing.T) map[string][]string {
	t.Helper()
	fresh := install(t)
	out := map[string][]string{}
	for _, name := range collections {
		for _, r := range rules(mustCollection(t, fresh, name)) {
			v := "locked"
			if r != nil {
				v = *r
			}
			out[name] = append(out[name], v)
		}
	}
	return out
}

func rules(c *core.Collection) []*string {
	return []*string{c.ListRule, c.ViewRule, c.CreateRule, c.UpdateRule, c.DeleteRule}
}

// An organization that installed the CRM before its rules were roles is closed
// the next time its Base opens, with nothing for anyone to run. A rule the
// organization wrote stays.
func TestAnExistingCrmIsClosedWhenItsBaseOpens(t *testing.T) {
	app := install(t)
	opened(t, app)
	mine := `@request.auth.role = "owner"`
	people := mustCollection(t, app, "people")
	people.ListRule = types.Pointer(mine)
	if err := app.Save(people); err != nil {
		t.Fatal(err)
	}

	openAgain(t, app)

	for name, want := range current(t) {
		for i, r := range rules(mustCollection(t, app, name)) {
			got := "locked"
			if r != nil {
				got = *r
			}
			if name == "people" && i == 0 {
				continue // the organization's own
			}
			if got != want[i] {
				t.Errorf("%s: rule %d is %q, want %q", name, i, got, want[i])
			}
		}
	}
	if got := *mustCollection(t, app, "people").ListRule; got != mine {
		t.Errorf("the organization's own rule became %q", got)
	}
}

// Where a shipped rule cannot be applied, the operation is locked rather than
// left open, and the Base still opens.
func TestARuleThatCannotBeAppliedLocksTheOperation(t *testing.T) {
	app := install(t)
	opened(t, app)
	// an organization that dropped the field the new activity rules read
	activities := mustCollection(t, app, "activities")
	activities.Fields.RemoveByName("data")
	if err := app.Save(activities); err != nil {
		t.Fatal(err)
	}

	openAgain(t, app)

	got := mustCollection(t, app, "activities")
	if got.CreateRule != nil {
		t.Errorf("the create rule was left as %q, want locked", *got.CreateRule)
	}
	want := current(t)["activities"]
	if got.ListRule == nil || *got.ListRule != want[0] || got.UpdateRule == nil || *got.UpdateRule != want[3] {
		t.Errorf("the rules that do apply were not: %v", rules(got))
	}
}

// A Base with no CRM is left as it is, a collection of the same name included.
func TestABaseWithoutTheCrmIsNotTouched(t *testing.T) {
	app, err := tests.NewTestApp()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)
	open := `@request.auth.id != ""`
	notes := core.NewBaseCollection("notes")
	notes.ListRule, notes.DeleteRule = types.Pointer(open), types.Pointer(open)
	if err := app.Save(notes); err != nil {
		t.Fatal(err)
	}

	openAgain(t, app)

	got := mustCollection(t, app, "notes")
	if *got.ListRule != open || *got.DeleteRule != open {
		t.Errorf("notes changed: %q %q", *got.ListRule, *got.DeleteRule)
	}
	if _, err := app.FindCollectionByNameOrId("people"); err == nil {
		t.Error("the migration installed a CRM")
	}
}
