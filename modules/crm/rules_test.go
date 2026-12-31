package crm_test

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/golang-jwt/jwt/v5"
	"hanzo.ai/base/apis"
	"hanzo.ai/base/core"
	"hanzo.ai/base/modules"
	"hanzo.ai/base/modules/crm"
	"hanzo.ai/base/tests"
	"hanzo.ai/base/tools/types"
)

// workspace is the CRM installed in acme's Base, asked over HTTP by people IAM
// vouches for.
type workspace struct {
	t    *testing.T
	app  *tests.TestApp
	iam  *tests.IAM
	mux  http.Handler
	who  map[string]string
}

func newWorkspace(t *testing.T, app *tests.TestApp) *workspace {
	iam := tests.NewIAM(t)
	app.Store().Set(apis.StoreKeyExternalAuthOnly, true)
	app.Store().Set(apis.StoreKeyJWKSURL, iam.URL)
	app.Store().Set(apis.StoreKeyTenant, "acme")

	w := &workspace{t: t, app: app, iam: iam, mux: tests.Router(t, app), who: map[string]string{"signed out": ""}}
	for name, in := range map[string][2]string{
		"owner":    {"acme", "owner"},
		"admin":    {"acme", "admin"},
		"member":   {"acme", "member"},
		"colleague": {"acme", "member"},
		"outsider": {"zoo", "owner"},
	} {
		w.who[name] = "Bearer " + iam.Token(t, jwt.MapClaims{"sub": in[0] + "/" + name, "email": name + "@" + in[0] + ".test", "name": name,
			"orgs": []any{map[string]any{"org": in[0], "role": in[1]}}})
	}
	return w
}

func (w *workspace) do(who, method, path, contentType, body string) (int, map[string]any) {
	w.t.Helper()
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, path, nil)
	} else {
		req = httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", contentType)
	}
	if token := w.who[who]; token != "" {
		req.Header.Set("Authorization", token)
	}
	rec := httptest.NewRecorder()
	w.mux.ServeHTTP(rec, req)
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func (w *workspace) records(who, method, collection, id, body string) (int, map[string]any) {
	w.t.Helper()
	path := "/v1/collections/" + collection + "/records"
	if id != "" {
		path += "/" + id
	}
	return w.do(who, method, path, "application/json", body)
}

func (w *workspace) create(who, collection, body string) string {
	w.t.Helper()
	code, out := w.records(who, http.MethodPost, collection, "", body)
	if code != 200 {
		w.t.Fatalf("%s creates %s %s: %d %v", who, collection, body, code, out)
	}
	return out["id"].(string)
}

const person = `{"name":{"firstName":"Ada"},"emails":{"primaryEmail":"ada@example.test"}}`

func TestSignedOutAndOtherOrgsReachNothing(t *testing.T) {
	w := newWorkspace(t, install(t))
	id := w.create("owner", "people", person)

	for _, who := range []string{"signed out", "outsider"} {
		for _, name := range collections {
			if code, out := w.records(who, http.MethodGet, name, "", ""); code == 200 && out["totalItems"] != float64(0) {
				t.Errorf("%s lists %s: %d %v", who, name, code, out)
			}
		}
		for _, c := range []struct{ method, id, body string }{
			{http.MethodGet, id, ""},
			{http.MethodPost, "", person},
			{http.MethodPatch, id, `{"job_title":"x"}`},
			{http.MethodDelete, id, ""},
		} {
			if code, out := w.records(who, c.method, "people", c.id, c.body); code < 400 {
				t.Errorf("%s %s people: %d %v", who, c.method, code, out)
			}
		}
	}
	if n, _ := w.app.CountRecords("people"); n != 1 {
		t.Fatalf("people: %d", n)
	}
}

func TestAMemberReadsAndWritesButDoesNotEraseContacts(t *testing.T) {
	w := newWorkspace(t, install(t))

	for _, name := range []string{"people", "companies", "opportunities", "candidates", "applications"} {
		body := `{"name":"x"}`
		switch name {
		case "people", "candidates":
			body = person
		case "applications":
			body = `{"company":"x"}`
		}
		id := w.create("member", name, body)

		if code, _ := w.records("member", http.MethodGet, name, id, ""); code != 200 {
			t.Errorf("member reads %s: %d", name, code)
		}
		if code, out := w.records("colleague", http.MethodPatch, name, id, `{}`); code != 200 {
			t.Errorf("colleague writes %s: %d %v", name, code, out)
		}
		if code, _ := w.records("member", http.MethodDelete, name, id, ""); code < 400 {
			t.Errorf("member erases %s: %d", name, code)
		}
		if code, out := w.records("admin", http.MethodDelete, name, id, ""); code != 204 {
			t.Errorf("admin erases %s: %d %v", name, code, out)
		}
		if code, out := w.records("owner", http.MethodDelete, name, w.create("member", name, body), ""); code != 204 {
			t.Errorf("owner erases %s: %d %v", name, code, out)
		}
	}

	// a note, a task or an attachment is its writer's to remove, or an admin's
	for _, name := range []string{"notes", "tasks"} {
		mine := w.create("member", name, `{"title":"x"}`)
		if code, _ := w.records("colleague", http.MethodDelete, name, mine, ""); code < 400 {
			t.Errorf("colleague removes another's %s: %d", name, code)
		}
		if code, out := w.records("member", http.MethodDelete, name, mine, ""); code != 204 {
			t.Errorf("member removes own %s: %d %v", name, code, out)
		}
	}

	// automations are the admins' to manage
	flow := `{"name":"x","trigger_object":"people","trigger_event":"created"}`
	if code, _ := w.records("member", http.MethodPost, "crm_workflows", "", flow); code < 400 {
		t.Errorf("member makes a workflow: %d", code)
	}
	id := w.create("owner", "crm_workflows", flow)
	if code, _ := w.records("member", http.MethodPatch, "crm_workflows", id, `{"enabled":true}`); code < 400 {
		t.Errorf("member enables a workflow: %d", code)
	}
	if code, _ := w.records("member", http.MethodGet, "crm_workflows", id, ""); code != 200 {
		t.Errorf("member reads a workflow: %d", code)
	}
}

func TestAnActivityIsItsCallers(t *testing.T) {
	w := newWorkspace(t, install(t))
	ada := w.create("owner", "people", person)

	stored := func(id string) (string, string) {
		r, err := w.app.FindRecordById("activities", id)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(r)
		var out struct {
			CreatedBy struct{ Id string } `json:"created_by"`
			Data      json.RawMessage     `json:"data"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		return out.CreatedBy.Id, string(out.Data)
	}

	// created_by is the server's, whatever the request says
	id := w.create("member", "activities", `{"kind":"note","person":"`+ada+`","created_by":{"id":"acme/owner","name":"owner"},"data":{"actor":"member@acme.test","event":"note"}}`)
	by, _ := stored(id)
	if code, _ := w.records("member", http.MethodPatch, "activities", id, `{"created_by":{"id":"acme/owner"},"subject":"s"}`); code != 200 {
		t.Fatalf("member writes own activity: %d", code)
	}
	if again, _ := stored(id); again != by || strings.Contains(by, "owner") {
		t.Fatalf("created_by %q then %q", by, again)
	}

	// an actor named in its data is the caller's own
	forged := []string{
		`{"kind":"note","data":{"actor":"owner@acme.test"}}`,
		`{"kind":"note","data":{"actor":{"email":"member@acme.test"}}}`,
	}
	for _, body := range forged {
		if code, out := w.records("member", http.MethodPost, "activities", "", body); code < 400 {
			t.Errorf("member records as another: %s -> %d %v", body, code, out)
		}
	}
	// the same, sent as a form, whose JSON is kept as written
	for _, data := range []string{`{"actor":"owner@acme.test"}`, `{"actor":"member@acme.test","actor":"owner@acme.test"}`} {
		var buf bytes.Buffer
		form := multipart.NewWriter(&buf)
		_ = form.WriteField("kind", "note")
		_ = form.WriteField("data", data)
		_ = form.Close()
		code, out := w.do("member", http.MethodPost, "/v1/collections/activities/records", form.FormDataContentType(), buf.String())
		if code == 200 {
			if _, kept := stored(out["id"].(string)); strings.Contains(kept, "owner@") {
				t.Errorf("member records as another by form: %s kept as %s", data, kept)
			}
		}
	}

	// and it is fixed once written
	for _, who := range []string{"member", "admin", "owner"} {
		for _, body := range []string{`{"data":{"actor":"owner@acme.test"}}`, `{"data":{}}`, `{"data":null}`} {
			if code, out := w.records(who, http.MethodPatch, "activities", id, body); code < 400 {
				t.Errorf("%s rewrites the data %s: %d %v", who, body, code, out)
			}
		}
	}
	if _, data := stored(id); !strings.Contains(data, "member@acme.test") {
		t.Fatalf("data %s", data)
	}

	if code, _ := w.records("colleague", http.MethodPatch, "activities", id, `{"subject":"mine"}`); code < 400 {
		t.Errorf("colleague rewrites another's activity: %d", code)
	}
	if code, _ := w.records("member", http.MethodDelete, "activities", id, ""); code < 400 {
		t.Errorf("member erases an activity: %d", code)
	}
}

// A reinstall closes a CRM installed with the rules that admitted anyone signed
// in, and keeps a rule the org wrote.
func TestAReinstallClosesAnOpenCrm(t *testing.T) {
	app := install(t)
	open := `@request.auth.id != ""`
	people := mustCollection(t, app, "people")
	closed := *people.DeleteRule
	mine := `@request.auth.role = "owner"`
	people.DeleteRule, people.ListRule = types.Pointer(open), types.Pointer(mine)
	if err := app.Save(people); err != nil {
		t.Fatal(err)
	}
	if _, err := modules.Install(app, crm.Name); err != nil {
		t.Fatal(err)
	}
	people = mustCollection(t, app, "people")
	if *people.DeleteRule != closed || *people.ListRule != mine {
		t.Fatalf("rules %q %q", *people.DeleteRule, *people.ListRule)
	}
}

// A CRM whose collections hold no rules serves no one but a superuser, and
// installing the module writes none over them.
func TestAWorkspaceWithoutRulesServesNothing(t *testing.T) {
	app, err := tests.NewTestApp()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)
	bare := core.NewBaseCollection("people")
	bare.Fields.Add(&core.TextField{Name: "job_title"})
	if err := app.Save(bare); err != nil {
		t.Fatal(err)
	}
	if _, err := modules.Install(app, crm.Name); err != nil {
		t.Fatal(err)
	}
	w := newWorkspace(t, app)
	for _, who := range []string{"owner", "admin", "member", "outsider", "signed out"} {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			body := ""
			if method == http.MethodPost {
				body = `{}`
			}
			if code, out := w.records(who, method, "people", "", body); code < 400 {
				t.Errorf("%s %s people: %d %v", who, method, code, out)
			}
		}
	}
}
