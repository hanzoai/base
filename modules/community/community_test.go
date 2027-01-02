package community_test

import (
	"strings"
	"testing"

	"hanzo.ai/base/core"
	"hanzo.ai/base/modules"
	"hanzo.ai/base/modules/community"
	"hanzo.ai/base/tests"
)

var collections = []string{
	"community_categories",
	"community_tags",
	"community_topics",
	"community_posts",
	"community_votes",
}

func install(t *testing.T) *tests.TestApp {
	t.Helper()
	app, err := tests.NewTestApp()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)

	g, err := modules.Install(app, community.Name)
	if err != nil {
		t.Fatalf("install: %v", err)
	}
	if strings.Join(g.Created, ",") != strings.Join(collections, ",") {
		t.Fatalf("created %v", g.Created)
	}
	return app
}

func TestCommunityModuleInstallsAndReinstallsIdempotently(t *testing.T) {
	app := install(t)

	g, err := modules.Install(app, community.Name)
	if err != nil {
		t.Fatal(err)
	}
	if len(g.Created) != 0 || len(g.Grown) != 0 || len(g.Kept) != 0 {
		t.Fatalf("a second install must change nothing: %+v", g)
	}
}

func TestCommunityRulesAndLabels(t *testing.T) {
	app := install(t)

	const authRule = `@request.auth.id != ""`

	for _, name := range collections {
		c, err := app.FindCollectionByNameOrId(name)
		if err != nil {
			t.Fatalf("find %s: %v", name, err)
		}
		if c.Label == "" || c.Plural == "" || c.Icon == "" {
			t.Errorf("%s is not labelled: %q %q %q", name, c.Label, c.Plural, c.Icon)
		}
		if c.ListRule == nil || *c.ListRule != "" {
			t.Errorf("%s listRule must be public empty string, got %v", name, c.ListRule)
		}
		if c.ViewRule == nil || *c.ViewRule != "" {
			t.Errorf("%s viewRule must be public empty string, got %v", name, c.ViewRule)
		}
		for ruleName, rule := range map[string]*string{
			"createRule": c.CreateRule,
			"updateRule": c.UpdateRule,
			"deleteRule": c.DeleteRule,
		} {
			if rule == nil || *rule != authRule {
				t.Errorf("%s %s = %v, want %q", name, ruleName, rule, authRule)
			}
		}
		for _, f := range c.Fields {
			if f.GetName() == core.FieldNameId {
				continue
			}
			m := f.(core.FieldMetaHolder).Meta()
			if m.Label == "" || m.Icon == "" || m.Position == 0 {
				t.Errorf("%s.%s is not labelled: %+v", name, f.GetName(), *m)
			}
		}
	}
}

func TestCommunityRecordsCRUDAndRelation(t *testing.T) {
	app := install(t)

	save := func(col string, data map[string]any) *core.Record {
		t.Helper()
		c, err := app.FindCollectionByNameOrId(col)
		if err != nil {
			t.Fatal(err)
		}
		r := core.NewRecord(c)
		r.Load(data)
		if err := app.Save(r); err != nil {
			t.Fatalf("save %s: %v", col, err)
		}
		return r
	}

	save("community_categories", map[string]any{
		"slug":        "zen-models",
		"name":        "Zen Models",
		"description": "Zen 7 and Zen 8 open weights, quantization, and inference.",
		"color":       "#3b82f6",
		"position":    2,
		"org_id":      "hanzo",
	})

	save("community_tags", map[string]any{
		"slug":        "zen7",
		"name":        "zen7",
		"description": "Zen 7 MoE model family",
		"org_id":      "hanzo",
	})

	topic := save("community_topics", map[string]any{
		"slug":             "about-zen-models",
		"title":            "About the Zen Models category",
		"excerpt":          "Discussions for Zen 7, NVFP4, MLX, and GGUF serving.",
		"body":             "Welcome to the Zen Models category.",
		"category_slug":    "zen-models",
		"tags":             []string{"zen7"},
		"author_id":        "usr_hanzo_1",
		"author_name":      "Hanzo Team",
		"pinned":           true,
		"locked":           true,
		"solved":           false,
		"reply_count":      1,
		"view_count":       2100,
		"last_activity_at": "2026-12-01 00:00:00.000Z",
		"participants":     []map[string]any{{"id": "usr_hanzo_1", "name": "Hanzo Team"}},
		"org_id":           "hanzo",
	})

	post := save("community_posts", map[string]any{
		"topic_id":    topic.Id,
		"post_number": 2,
		"body":        "First reply with solution.",
		"author_id":   "usr_dev_2",
		"author_name": "Alex",
		"is_solution": true,
		"likes_count": 3,
		"org_id":      "hanzo",
	})

	save("community_votes", map[string]any{
		"target_type": "post",
		"target_id":   post.Id,
		"user_id":     "usr_hanzo_1",
		"value":       1,
		"org_id":      "hanzo",
	})

	got, err := app.FindRecordsByFilter("community_posts", `topic_id = {:tid}`, "+post_number", 0, 0, map[string]any{"tid": topic.Id})
	if err != nil || len(got) != 1 || !got[0].GetBool("is_solution") {
		t.Fatalf("posts query failed: %v %v", got, err)
	}

	// Duplicate vote by the same user on the same target must violate unique index.
	votesCol, _ := app.FindCollectionByNameOrId("community_votes")
	dup := core.NewRecord(votesCol)
	dup.Load(map[string]any{
		"target_type": "post",
		"target_id":   post.Id,
		"user_id":     "usr_hanzo_1",
		"value":       1,
		"org_id":      "hanzo",
	})
	if err := app.Save(dup); err == nil {
		t.Fatal("duplicate vote must be rejected by unique index")
	}
}
