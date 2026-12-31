package apis_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"hanzo.ai/base/core"
	"hanzo.ai/base/tests"
	"hanzo.ai/base/tools/logger"
)

// An import adds collections. It changes one that exists, its rules included,
// only when the request says `replace`, and then the change is logged with who
// made it. A request that fails changes nothing.
func TestCollectionImportAddsUnlessToldToReplace(t *testing.T) {
	t.Parallel()

	const (
		leads = `{"name":"leads","type":"base","fields":[{"name":"title","type":"text"}]}`
		deals = `{"name":"deals","type":"base","listRule":"@request.auth.id != ''",
			"fields":[{"name":"title","type":"text"},{"name":"amount","type":"number"}],
			"indexes":["CREATE INDEX idx_deals_title ON deals (title)"]}`
		rule = "@request.auth.id != ''"
	)

	// deals is as the last import of the deals document left it.
	unchanged := func(t testing.TB, app *tests.TestApp) {
		c, err := app.FindCollectionByNameOrId("deals")
		if err != nil {
			t.Fatalf("deals: %v", err)
		}
		if c.ListRule == nil || *c.ListRule != rule || c.ViewRule != nil || c.Fields.GetByName("amount") == nil || c.Fields.GetByName("stage") != nil {
			raw, _ := json.Marshal(c)
			t.Fatalf("deals was changed: %s", raw)
		}
	}
	absent := func(t testing.TB, app *tests.TestApp, name string) {
		if _, err := app.FindCollectionByNameOrId(name); err == nil {
			t.Fatalf("%s was created by a request that was refused", name)
		}
		if app.HasTable(name) {
			t.Fatalf("%s left its table behind", name)
		}
	}
	logged := func(t testing.TB, app *tests.TestApp, want ...string) {
		if h, ok := app.SlogLogger().Handler().(*logger.BatchHandler); ok {
			if err := h.WriteAll(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
		var logs []*core.Log
		if err := app.LogQuery().All(&logs); err != nil {
			t.Fatal(err)
		}
		for _, l := range logs {
			if strings.Contains(l.Message, "replaced by import") {
				raw, _ := json.Marshal(l.Data)
				for _, w := range want {
					if !strings.Contains(string(raw), w) {
						t.Fatalf("the replacement's log %s does not say %q", raw, w)
					}
				}
				return
			}
		}
		t.Fatal("the replacement was not logged")
	}

	for _, c := range []struct {
		name, body string
		status     int
		content    []string
		after      func(t testing.TB, app *tests.TestApp)
	}{
		{
			name:   "adds what is missing beside what is unchanged",
			body:   `{"collections":[` + leads + `,` + deals + `,{"name":"notes","type":"base","fields":[{"name":"body","type":"text"}]}]}`,
			status: 204,
			after: func(t testing.TB, app *tests.TestApp) {
				unchanged(t, app)
				if _, err := app.FindCollectionByNameOrId("notes"); err != nil {
					t.Fatalf("notes: %v", err)
				}
			},
		},
		{
			name:    "refuses a changed rule, and adds nothing beside it",
			body:    `{"collections":[{"name":"notes","type":"base"},{"name":"deals","listRule":""}]}`,
			status:  409,
			content: []string{`\"deals\"`, `listRule`},
			after: func(t testing.TB, app *tests.TestApp) {
				unchanged(t, app)
				absent(t, app, "notes")
			},
		},
		{
			name:    "refuses a rule opened on a locked operation",
			body:    `{"collections":[{"name":"deals","viewRule":""}]}`,
			status:  409,
			content: []string{`\"deals\"`, `viewRule`},
			after:   unchanged,
		},
		{
			name:    "refuses a dropped field",
			body:    `{"collections":[{"name":"deals","fields":[{"name":"title","type":"text"}]}]}`,
			status:  409,
			content: []string{`\"deals\"`, `amount`},
			after:   unchanged,
		},
		{
			name:    "refuses an added field on a collection that exists",
			body:    `{"collections":[{"name":"deals","fields":[{"name":"title","type":"text"},{"name":"amount","type":"number"},{"name":"stage","type":"text"}]}]}`,
			status:  409,
			content: []string{`\"deals\"`, `stage`},
			after:   unchanged,
		},
		{
			name:    "refuses a field of the same name set differently",
			body:    `{"collections":[{"name":"deals","fields":[{"name":"title","type":"text","hidden":true},{"name":"amount","type":"number"}]}]}`,
			status:  409,
			content: []string{`\"deals\"`, `title`},
			after:   unchanged,
		},
		{
			name:    "replaces when told to, and says who changed what",
			body:    `{"replace":true,"collections":[{"name":"deals","listRule":""}]}`,
			status:  204,
			content: nil,
			after: func(t testing.TB, app *tests.TestApp) {
				d, err := app.FindCollectionByNameOrId("deals")
				if err != nil || d.ListRule == nil || *d.ListRule != "" || d.Fields.GetByName("amount") == nil {
					t.Fatalf("deals was not replaced, or lost a field: %v %+v", err, d)
				}
				logged(t, app, "deals", "listRule", "acme")
			},
		},
		{
			name:    "a replacement that fails half-way leaves nothing behind",
			body:    `{"replace":true,"collections":[{"name":"deals","listRule":""},{"name":"notes","type":"base"},{"name":"broken","type":"base","listRule":"nosuchfield = 1"}]}`,
			status:  400,
			content: []string{`validation_collections_import_failure`},
			after: func(t testing.TB, app *tests.TestApp) {
				unchanged(t, app)
				absent(t, app, "notes")
				absent(t, app, "broken")
			},
		},
		{
			name:    "an addition that fails half-way leaves nothing behind",
			body:    `{"collections":[{"name":"notes","type":"base"},{"name":"broken","type":"base","listRule":"nosuchfield = 1"}]}`,
			status:  400,
			content: []string{`validation_collections_import_failure`},
			after: func(t testing.TB, app *tests.TestApp) {
				absent(t, app, "notes")
				absent(t, app, "broken")
			},
		},
	} {
		token, jwksURL := iamCaller(t, "acme", "admin")
		s := tests.ApiScenario{
			Name:            c.name,
			Method:          http.MethodPut,
			URL:             "/v1/collections/import",
			Body:            strings.NewReader(c.body),
			Headers:         map[string]string{"Authorization": "Bearer " + token},
			ExpectedStatus:  c.status,
			ExpectedContent: c.content,
			BeforeTestFunc: func(t testing.TB, app *tests.TestApp, e *core.ServeEvent) {
				orgBase(t, app, jwksURL, "acme")
				app.Settings().Logs.MaxDays = 1 // keep the log to read it back
				var doc map[string]any
				if err := json.Unmarshal([]byte(deals), &doc); err != nil {
					t.Fatal(err)
				}
				if err := app.ImportCollections([]map[string]any{doc}, false); err != nil {
					t.Fatal(err)
				}
			},
			AfterTestFunc: func(t testing.TB, app *tests.TestApp, _ *http.Response) { c.after(t, app) },
		}
		s.Test(t)
	}
}
