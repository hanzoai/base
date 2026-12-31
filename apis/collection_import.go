package apis

import (
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"

	validation "github.com/go-ozzo/ozzo-validation/v4"
	"hanzo.ai/base/core"
)

func collectionsImport(e *core.RequestEvent) error {
	form := new(collectionsImportForm)

	err := e.BindBody(form)
	if err != nil {
		return firstApiError(err, e.BadRequestError("An error occurred while loading the submitted data.", err))
	}

	err = form.validate()
	if err != nil {
		return firstApiError(err, e.BadRequestError("An error occurred while validating the submitted data.", err))
	}

	// An org admin grows and changes its own base collections. It deletes none
	// by omission: deleteMissing drops every collection the document leaves
	// out, the ones that are not the org's to touch among them.
	var names []string
	current, after, err := importedCollections(e.App, form.Collections)
	if err != nil {
		return e.BadRequestError("An error occurred while loading the submitted data.", err)
	}
	removable := unmarked(current, after)
	if !e.HasSuperuserAuth() {
		if form.DeleteMissing {
			return e.ForbiddenError("An org admin cannot import with deleteMissing.", nil)
		}

		if len(removable) > 0 {
			return e.ForbiddenError(onlySuperuserUnmarks, nil)
		}
		if err := refuseUnmanageable(e, "import", append(current, after...)...); err != nil {
			return err
		}
		for _, c := range after {
			names = append(names, c.Name)
		}
	}

	// deleteMissing removes what the documents leave out, so it replaces.
	if form.DeleteMissing && !form.Replace {
		return e.BadRequestError("deleteMissing removes collections and fields; send replace: true with it.", nil)
	}

	event := new(core.CollectionsImportRequestEvent)
	event.RequestEvent = e
	event.CollectionsData = form.Collections
	event.DeleteMissing = form.DeleteMissing

	return event.App.OnCollectionsImportRequest().Trigger(event, func(e *core.CollectionsImportRequestEvent) error {
		replaced, importErr := importCollections(e.App, e.CollectionsData, e.DeleteMissing, form.Replace)
		if errors.Is(importErr, errWouldChange) {
			return e.Error(http.StatusConflict, wouldChange(replaced), nil)
		}
		if importErr == nil {
			logOrgAdminSchemaChange(e.RequestEvent, "import", names...)
			logReplaced(e.RequestEvent, replaced)

			for _, name := range removable {
				audit(e.RequestEvent, "base: append-only removed", "collection", name)
			}

			return execAfterSuccessTx(true, e.App, func() error {
				return e.NoContent(http.StatusNoContent)
			})
		}

		// validation failure
		var validationErrors validation.Errors
		if errors.As(importErr, &validationErrors) {
			return e.BadRequestError("Failed to import collections.", validationErrors)
		}

		// generic/db failure
		return e.BadRequestError("Failed to import collections.", validation.Errors{"collections": validation.NewError(
			"validation_collections_import_failure",
			"Failed to import the collections configuration. Raw error:\n"+importErr.Error(),
		)})
	})
}

var errWouldChange = errors.New("the import would change collections that exist")

// importCollections imports docs in one transaction and returns what it changed
// in collections that existed. Without replace it only adds: a collection that
// exists is left untouched, and one the documents describe differently refuses
// the whole import with errWouldChange.
func importCollections(app core.App, docs []map[string]any, deleteMissing, replace bool) (map[string][]string, error) {
	var changed map[string][]string

	err := app.RunInTransaction(func(txApp core.App) error {
		added, diff, err := core.CollectionChanges(txApp, docs)
		if err != nil {
			return err
		}
		changed = diff

		if !replace {
			if len(changed) > 0 {
				return errWouldChange
			}
			if len(added) == 0 {
				return nil
			}
			return txApp.ImportCollections(added, false)
		}

		if deleteMissing {
			if err := noteDeleted(txApp, docs, changed); err != nil {
				return err
			}
		}
		return txApp.ImportCollections(docs, deleteMissing)
	})

	return changed, err
}

// noteDeleted adds to changed the collections a deleteMissing import removes.
func noteDeleted(app core.App, docs []map[string]any, changed map[string][]string) error {
	all, err := app.FindAllCollections()
	if err != nil {
		return err
	}
	for _, c := range all {
		named := slices.ContainsFunc(docs, func(doc map[string]any) bool {
			return doc["id"] == c.Id || doc["name"] == c.Name
		})
		if !c.System && !named {
			changed[c.Name] = []string{"deleted"}
		}
	}
	return nil
}

// wouldChange names each collection a refused import would change, and how.
func wouldChange(changed map[string][]string) string {
	var parts []string
	for _, name := range slices.Sorted(maps.Keys(changed)) {
		parts = append(parts, fmt.Sprintf("%q (%s)", name, strings.Join(changed[name], ", ")))
	}
	return "Nothing was imported: these collections exist and would change: " +
		strings.Join(parts, "; ") + ". Send replace: true to replace them"
}

// logReplaced records who replaced what in collections that existed.
func logReplaced(e *core.RequestEvent, changed map[string][]string) {
	if len(changed) == 0 {
		return
	}

	org, _ := e.Get(RequestEventKeyOrg).(string)
	sub, _ := e.Get(RequestEventKeySub).(string)
	if sub == "" && e.Auth != nil {
		sub = e.Auth.Id
	}

	e.App.Logger().Warn("base: collections replaced by import",
		"org", org,
		"sub", sub,
		"superuser", e.HasSuperuserAuth(),
		"changes", changed,
	)
}

// -------------------------------------------------------------------

type collectionsImportForm struct {
	Collections   []map[string]any `form:"collections" json:"collections"`
	DeleteMissing bool             `form:"deleteMissing" json:"deleteMissing"`
	// Replace lets the import change collections that exist. Without it the
	// import only adds.
	Replace bool `form:"replace" json:"replace"`
}

func (form *collectionsImportForm) validate() error {
	return validation.ValidateStruct(form,
		validation.Field(&form.Collections, validation.Required),
	)
}
