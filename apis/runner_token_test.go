package apis_test

import (
	"net/http"
	"testing"

	"github.com/golang-jwt/jwt/v5"
	"hanzo.ai/base/apis"
	"hanzo.ai/base/core"
	"hanzo.ai/base/tests"
	"hanzo.ai/base/tools/types"
)

// IAM signs an organization's CI runner a token the Factory reads and nothing else
// is meant to: an access token for client hanzo-git, scope `runner`, the org alone
// in `orgs` with the role admin, no `type`, and the marker `hanzo_runner`. That is
// also the shape of a person who administers the org, so the marker is the only
// thing that tells them apart, and a Base that reads the token as the person hands
// the runner every rule written for an org admin.
func runnerClaims(org string) jwt.MapClaims {
	return jwt.MapClaims{
		"sub":          org + "/" + org + "-runner",
		"owner":        org,
		"aud":          []any{"hanzo-git"},
		"tokenType":    "access-token",
		"scope":        "runner",
		"orgs":         []any{map[string]any{"org": org, "role": "admin"}},
		"hanzo_runner": map[string]any{"for": org, "kind": "org", "id": "reg_x"},
	}
}

// ofAnotherKind is claims with one claim replaced or, for a nil value, removed.
func ofAnotherKind(c jwt.MapClaims, claim string, value any) jwt.MapClaims {
	out := jwt.MapClaims{}
	for k, v := range c {
		out[k] = v
	}
	if value == nil {
		delete(out, claim)
	} else {
		out[claim] = value
	}
	return out
}

func TestARunnerTokenIsNoSession(t *testing.T) {
	t.Parallel()

	person := ofAnotherKind(runnerClaims("acme"), "hanzo_runner", nil)

	scenarios := []struct {
		name   string
		claims jwt.MapClaims
		rule   string
		expect string
	}{
		{"control: the person with the runner's claims administers the org", person, `@request.auth.admin = true`, `"totalItems":1`},
		{"control: that person is a signed-in caller", person, `@request.auth.id != ""`, `"totalItems":1`},
		{"the runner is not an org admin", runnerClaims("acme"), `@request.auth.admin = true`, `"totalItems":0`},
		{"the runner holds no role", runnerClaims("acme"), `@request.auth.role = "admin"`, `"totalItems":0`},
		{"the runner is not signed in at all", runnerClaims("acme"), `@request.auth.id != ""`, `"totalItems":0`},
	}

	for _, s := range scenarios {
		token, jwksURL := mintIAMToken(t, s.claims)

		scenario := tests.ApiScenario{
			Name:            s.name,
			Method:          http.MethodGet,
			URL:             "/v1/collections/secrets/records",
			Headers:         map[string]string{"Authorization": "Bearer " + token},
			ExpectedStatus:  200,
			ExpectedContent: []string{s.expect},
			BeforeTestFunc: func(t testing.TB, app *tests.TestApp, e *core.ServeEvent) {
				app.Store().Set(apis.StoreKeyExternalAuthOnly, true)
				app.Store().Set(apis.StoreKeyJWKSURL, jwksURL)

				c := core.NewBaseCollection("secrets")
				c.ListRule = types.Pointer(s.rule)
				c.Fields.Add(&core.TextField{Name: "title"})
				if err := app.Save(c); err != nil {
					t.Fatal(err)
				}
				r := core.NewRecord(c)
				r.Set("title", "the plan")
				if err := app.Save(r); err != nil {
					t.Fatal(err)
				}
			},
		}

		scenario.Test(t)
	}
}

// Standard mode tries the Base's own tokens first and IAM's second; a runner's is
// refused by the second as it is by the only one external mode has.
func TestARunnerTokenIsNoSessionInStandardMode(t *testing.T) {
	t.Parallel()

	for _, s := range []struct {
		name   string
		claims jwt.MapClaims
		expect string
	}{
		{"control: the person", ofAnotherKind(runnerClaims("acme"), "hanzo_runner", nil), `"totalItems":1`},
		{"the runner", runnerClaims("acme"), `"totalItems":0`},
	} {
		token, jwksURL := mintIAMToken(t, s.claims)

		scenario := tests.ApiScenario{
			Name:            s.name,
			Method:          http.MethodGet,
			URL:             "/v1/collections/secrets/records",
			Headers:         map[string]string{"Authorization": "Bearer " + token},
			ExpectedStatus:  200,
			ExpectedContent: []string{s.expect},
			BeforeTestFunc: func(t testing.TB, app *tests.TestApp, e *core.ServeEvent) {
				app.Store().Set(apis.StoreKeyJWKSURL, jwksURL)

				c := core.NewBaseCollection("secrets")
				c.ListRule = types.Pointer(`@request.auth.admin = true`)
				c.Fields.Add(&core.TextField{Name: "title"})
				if err := app.Save(c); err != nil {
					t.Fatal(err)
				}
				r := core.NewRecord(c)
				r.Set("title", "the plan")
				if err := app.Save(r); err != nil {
					t.Fatal(err)
				}
			},
		}

		scenario.Test(t)
	}
}

// A program's token names its org with whatever role IAM wrote there, and that role
// is not an authority a rule may read: a machine is a member of the org it works
// for, whatever its membership says.
func TestAMachineHoldsNoRoleInAnOrg(t *testing.T) {
	t.Parallel()

	person := jwt.MapClaims{
		"sub":   "acme/ann",
		"orgs":  []any{map[string]any{"org": "acme", "role": "admin"}},
		"email": "ann@acme.test",
	}
	program := ofAnotherKind(person, "type", "application")
	program["sub"] = "acme/acme-app"

	for _, s := range []struct {
		name   string
		claims jwt.MapClaims
		rule   string
		expect string
	}{
		{"control: a person's admin role is read", person, `@request.auth.role = "admin"`, `"totalItems":1`},
		{"a program is no admin", program, `@request.auth.role = "admin"`, `"totalItems":0`},
		{"a program is a member", program, `@request.auth.role = "member"`, `"totalItems":1`},
	} {
		token, jwksURL := mintIAMToken(t, s.claims)

		scenario := tests.ApiScenario{
			Name:            s.name,
			Method:          http.MethodGet,
			URL:             "/v1/collections/secrets/records",
			Headers:         map[string]string{"Authorization": "Bearer " + token},
			ExpectedStatus:  200,
			ExpectedContent: []string{s.expect},
			BeforeTestFunc: func(t testing.TB, app *tests.TestApp, e *core.ServeEvent) {
				app.Store().Set(apis.StoreKeyExternalAuthOnly, true)
				app.Store().Set(apis.StoreKeyJWKSURL, jwksURL)

				c := core.NewBaseCollection("secrets")
				c.ListRule = types.Pointer(s.rule)
				c.Fields.Add(&core.TextField{Name: "title"})
				if err := app.Save(c); err != nil {
					t.Fatal(err)
				}
				r := core.NewRecord(c)
				r.Set("title", "the plan")
				if err := app.Save(r); err != nil {
					t.Fatal(err)
				}
			},
		}

		scenario.Test(t)
	}
}
