package apis_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/golang-jwt/jwt/v5"
	"hanzo.ai/base/apis"
	"hanzo.ai/base/core"
	"hanzo.ai/base/tests"
	"hanzo.ai/base/tools/logger"
	"hanzo.ai/base/tools/types"
)

// records is acme's Base holding ordinary drafts, records its rules never let
// anyone delete, a mix, and an append-only log with a parent its entries follow.
type records struct {
	t   *testing.T
	app *tests.TestApp
	mux http.Handler
	who map[string]string
}

func newRecords(t *testing.T) *records {
	app, err := tests.NewTestApp()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)
	app.Settings().Logs.MaxDays = 1

	iam := tests.NewIAM(t)
	app.Store().Set(apis.StoreKeyJWKSURL, iam.URL)
	app.Store().Set(apis.StoreKeyTenant, "acme")
	r := &records{t: t, app: app, mux: tests.Router(t, app), who: map[string]string{}}
	for name, in := range map[string][2]string{"admin": {"acme", "admin"}, "member": {"acme", "member"}, "outsider": {"zoo", "owner"}} {
		r.who[name] = "Bearer " + iam.Token(t, jwt.MapClaims{"sub": in[0] + "/" + name, "email": name + "@" + in[0] + ".test", "name": name,
			"orgs": []any{map[string]any{"org": in[0], "role": in[1]}}})
	}
	superuser, err := app.FindAuthRecordByEmail(core.CollectionNameSuperusers, "test@example.com")
	if err != nil {
		t.Fatal(err)
	}
	token, err := superuser.NewAuthToken()
	if err != nil {
		t.Fatal(err)
	}
	r.who["superuser"] = token

	admins := types.Pointer("@request.auth.admin = true")
	add := func(name string, rule *string, appendOnly bool, extra ...core.Field) *core.Collection {
		c := core.NewBaseCollection(name)
		c.Fields.Add(&core.TextField{Name: "title"})
		c.Fields.Add(extra...)
		c.DeleteRule, c.AppendOnly = rule, appendOnly
		if err := app.Save(c); err != nil {
			t.Fatal(err)
		}
		return c
	}
	put := func(c *core.Collection, title string, set map[string]any) string {
		rec := core.NewRecord(c)
		rec.Load(set)
		rec.Set("title", title)
		if err := app.Save(rec); err != nil {
			t.Fatal(err)
		}
		return rec.Id
	}

	drafts, locked := add("drafts", admins, false), add("erasures", nil, false)
	mixed := add("mixed", types.Pointer(`title = "draft"`), false)
	cases := add("cases", admins, false)
	trail := add("trail", admins, true, &core.RelationField{Name: "case", CollectionId: cases.Id, CascadeDelete: true, MaxSelect: 1})
	for _, c := range []*core.Collection{drafts, locked, mixed} {
		put(c, "draft", nil)
		put(c, "draft", nil)
	}
	put(mixed, "final", nil)
	put(trail, "erased ada", map[string]any{"case": put(cases, "case", nil)})
	return r
}

func (r *records) do(who, method, path, body string) (int, string) {
	r.t.Helper()
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, path, nil)
	} else {
		req = httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", r.who[who])
	rec := httptest.NewRecorder()
	r.mux.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func (r *records) truncate(who, collection string) (int, string) {
	r.t.Helper()
	return r.do(who, http.MethodDelete, "/v1/collections/"+collection+"/truncate", "")
}

func (r *records) count(collection string) int64 {
	r.t.Helper()
	n, err := r.app.CountRecords(collection)
	if err != nil {
		r.t.Fatal(err)
	}
	return n
}

// logged is the data of every audit entry with message.
func (r *records) logged(message string) []string {
	r.t.Helper()
	if h, ok := r.app.SlogLogger().Handler().(*logger.BatchHandler); ok {
		if err := h.WriteAll(context.Background()); err != nil {
			r.t.Fatal(err)
		}
	}
	var logs []*core.Log
	if err := r.app.LogQuery().All(&logs); err != nil {
		r.t.Fatal(err)
	}
	var out []string
	for _, l := range logs {
		if l.Message == message {
			raw, _ := json.Marshal(l.Data)
			out = append(out, string(raw))
		}
	}
	return out
}

func TestTruncateKeepsTheDeleteRule(t *testing.T) {
	r := newRecords(t)

	for _, c := range []struct {
		who, collection string
		status          int
	}{
		{"member", "drafts", 403},
		{"outsider", "drafts", 403},
		{"admin", "erasures", 403},
		{"admin", "mixed", 403},
	} {
		before := r.count(c.collection)
		if code, body := r.truncate(c.who, c.collection); code != c.status || r.count(c.collection) != before {
			t.Errorf("%s truncates %s: %d %s, %d of %d left", c.who, c.collection, code, body, r.count(c.collection), before)
		}
	}
	if got := r.logged("base: collection truncated"); len(got) != 0 {
		t.Errorf("a refused truncate was logged as done: %v", got)
	}

	if code, body := r.truncate("admin", "drafts"); code != 204 || r.count("drafts") != 0 {
		t.Fatalf("admin truncates drafts: %d %s", code, body)
	}
	// a superuser is bound by no rule, and is recorded like anyone
	if code, body := r.truncate("superuser", "erasures"); code != 204 || r.count("erasures") != 0 {
		t.Fatalf("superuser truncates erasures: %d %s", code, body)
	}
	got := strings.Join(r.logged("base: collection truncated"), "\n")
	for _, want := range []string{`"sub":"acme/admin"`, `"collection":"drafts"`, `"collection":"erasures"`, `"records":2`, `"superuser":true`} {
		if !strings.Contains(got, want) {
			t.Errorf("the truncate log lacks %s: %s", want, got)
		}
	}
}

func TestAnAppendOnlyCollectionKeepsItsRecords(t *testing.T) {
	r := newRecords(t)

	trail, err := r.app.FindCollectionByNameOrId("trail")
	if err != nil {
		t.Fatal(err)
	}
	rec, err := r.app.FindFirstRecordByData("trail", "title", "erased ada")
	if err != nil {
		t.Fatal(err)
	}

	for _, who := range []string{"admin", "superuser"} {
		for name, c := range map[string]struct{ method, path, body string }{
			"truncate":          {http.MethodDelete, "/v1/collections/trail/truncate", ""},
			"delete a record":   {http.MethodDelete, "/v1/collections/trail/records/" + rec.Id, ""},
			"drop it":           {http.MethodDelete, "/v1/collections/trail", ""},
			"drop by cascade":   {http.MethodDelete, "/v1/collections/cases/records/" + rec.GetString("case"), ""},
			"truncate a parent": {http.MethodDelete, "/v1/collections/cases/truncate", ""},
		} {
			if code, body := r.do(who, c.method, c.path, c.body); code < 400 {
				t.Errorf("%s, %s: %d %s", who, name, code, body)
			}
		}
	}
	if err := r.app.Delete(rec); err == nil {
		t.Error("the server deleted an append-only record")
	}

	// an org admin neither unmarks it nor drops what it holds
	for name, c := range map[string]struct{ method, path, body string }{
		"unmark":           {http.MethodPatch, "/v1/collections/trail", `{"appendOnly":false}`},
		"unmark by import": {http.MethodPut, "/v1/collections/import", `{"replace":true,"collections":[{"name":"trail","type":"base","appendOnly":false}]}`},
		"drop a field":     {http.MethodPatch, "/v1/collections/trail", `{"fields":[{"name":"note","type":"text"}]}`},
	} {
		if code, body := r.do("admin", c.method, c.path, c.body); code < 400 {
			t.Errorf("admin, %s: %d %s", name, code, body)
		}
	}
	// nor does a replacing import that leaves it, or its field, out
	for name, body := range map[string]string{
		"without the collection": `{"replace":true,"deleteMissing":true,"collections":[{"name":"drafts","type":"base"}]}`,
		"without its field":      `{"replace":true,"deleteMissing":true,"collections":[{"id":"` + trail.Id + `","name":"trail","type":"base","fields":[]}]}`,
	} {
		if code, out := r.do("superuser", http.MethodPut, "/v1/collections/import", body); code < 400 {
			t.Errorf("superuser import %s: %d %s", name, code, out)
		}
	}
	trail, err = r.app.FindCollectionByNameOrId("trail")
	if err != nil || !trail.AppendOnly || trail.Fields.GetByName("title") == nil || r.count("trail") != 1 || r.count("cases") != 1 {
		t.Fatalf("trail was changed: %v %+v", err, trail)
	}

	// a superuser unmarks it, on the record, and only then can it be emptied
	if code, body := r.do("superuser", http.MethodPatch, "/v1/collections/trail", `{"appendOnly":false}`); code != 200 {
		t.Fatalf("superuser unmarks: %d %s", code, body)
	}
	if got := strings.Join(r.logged("base: append-only removed"), ""); !strings.Contains(got, `"trail"`) || !strings.Contains(got, `"sub"`) {
		t.Errorf("unmarking was not logged: %q", got)
	}
	if code, body := r.truncate("admin", "trail"); code != 204 || r.count("trail") != 0 {
		t.Fatalf("admin truncates the unmarked trail: %d %s", code, body)
	}
}
