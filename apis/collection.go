package apis

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	validation "github.com/go-ozzo/ozzo-validation/v4"
	"hanzo.ai/base/core"
	"hanzo.ai/base/tools/router"
	"hanzo.ai/base/tools/search"
	"hanzo.ai/base/tools/security"
	"hanzo.ai/dbx"
)

// bindCollectionApi registers the collection api endpoints and the corresponding handlers.
func bindCollectionApi(app core.App, rg *router.RouterGroup[*core.RequestEvent]) {
	// A superuser, or an org admin in its own org's Base: the org's schema is
	// the org's to change. Which collections an org admin may touch is each
	// route's to ask (refuseUnmanageable); a token secret is not among them.
	//
	// Reading it is every member's: a client draws a record by its schema (a
	// field's label, a select value's colour), so a member who could not read
	// it could not be shown the org's own data.
	subGroup := rg.Group("/collections")
	subGroup.GET("", collectionsList).Bind(RequireSchemaReadAuth())
	subGroup.POST("", collectionCreate).Bind(RequireSchemaAuth())
	subGroup.GET("/{collection}", collectionView).Bind(RequireSchemaReadAuth())
	subGroup.PATCH("/{collection}", collectionUpdate).Bind(RequireSchemaAuth())
	subGroup.POST("/{collection}/rotate", collectionRotate).Bind(RequireSuperuserAuth())
	subGroup.DELETE("/{collection}", collectionDelete).Bind(RequireSchemaAuth())
	subGroup.DELETE("/{collection}/truncate", collectionTruncate).Bind(RequireSchemaAuth())
	subGroup.PUT("/import", collectionsImport).Bind(RequireSchemaAuth())
	subGroup.GET("/meta/scaffolds", collectionScaffolds).Bind(RequireSchemaAuth())
}

// readsBasesOwn reports whether a request may read the collections Base keeps for
// itself (system collections and the underscore-named tables): a superuser's and
// an org admin's, never a member's.
func readsBasesOwn(e *core.RequestEvent) bool {
	return e.HasSuperuserAuth() || IsOrgAdmin(e)
}

func collectionsList(e *core.RequestEvent) error {
	fieldResolver := search.NewSimpleFieldResolver(
		e.App.Dialect(),
		"id", "created", "updated", "name", "system", "type",
	)

	collections := []*core.Collection{}

	query := e.App.CollectionQuery()
	if !readsBasesOwn(e) {
		query.AndWhere(dbx.NewExp("[[system]] = {:no} AND substr([[name]], 1, 1) != '_'", dbx.Params{"no": false}))
	}

	result, err := search.NewProvider(fieldResolver).
		Query(query).
		ParseAndExec(e.Request.URL.Query().Encode(), &collections)

	if err != nil {
		return e.BadRequestError("", err)
	}

	event := new(core.CollectionsListRequestEvent)
	event.RequestEvent = e
	event.Collections = collections
	event.Result = result

	return event.App.OnCollectionsListRequest().Trigger(event, func(e *core.CollectionsListRequestEvent) error {
		return execAfterSuccessTx(true, e.App, func() error {
			return e.JSON(http.StatusOK, e.Result)
		})
	})
}

func collectionView(e *core.RequestEvent) error {
	collection, err := e.App.FindCachedCollectionByNameOrId(e.Request.PathValue("collection"))
	if err != nil || collection == nil {
		return e.NotFoundError("", err)
	}
	if !readsBasesOwn(e) && (collection.System || strings.HasPrefix(collection.Name, "_")) {
		return e.NotFoundError("", nil)
	}

	event := new(core.CollectionRequestEvent)
	event.RequestEvent = e
	event.Collection = collection

	return e.App.OnCollectionViewRequest().Trigger(event, func(e *core.CollectionRequestEvent) error {
		return execAfterSuccessTx(true, e.App, func() error {
			return e.JSON(http.StatusOK, e.Collection)
		})
	})
}

func collectionCreate(e *core.RequestEvent) error {
	// populate the minimal required factory collection data (if any)
	factoryExtract := struct {
		Type string `form:"type" json:"type"`
		Name string `form:"name" json:"name"`
	}{}
	if err := e.BindBody(&factoryExtract); err != nil {
		return e.BadRequestError("Failed to load the collection type data due to invalid formatting.", err)
	}

	// create scaffold
	collection := core.NewCollection(factoryExtract.Type, factoryExtract.Name)

	// merge the scaffold with the submitted request data
	if err := e.BindBody(collection); err != nil {
		return e.BadRequestError("Failed to load the submitted data due to invalid formatting.", err)
	}

	if err := refuseUnmanageable(e, "create", collection); err != nil {
		return err
	}

	event := new(core.CollectionRequestEvent)
	event.RequestEvent = e
	event.Collection = collection

	return e.App.OnCollectionCreateRequest().Trigger(event, func(e *core.CollectionRequestEvent) error {
		if err := refuseUnmanageable(e.RequestEvent, "create", e.Collection); err != nil {
			return err
		}

		if err := e.App.Save(e.Collection); err != nil {
			// validation failure
			var validationErrors validation.Errors
			if errors.As(err, &validationErrors) {
				return e.BadRequestError("Failed to create collection.", validationErrors)
			}

			// other generic db error
			return e.BadRequestError("Failed to create collection. Raw error: \n"+err.Error(), nil)
		}

		logOrgAdminSchemaChange(e.RequestEvent, "create", e.Collection.Name)

		return execAfterSuccessTx(true, e.App, func() error {
			return e.JSON(http.StatusOK, e.Collection)
		})
	})
}

func collectionUpdate(e *core.RequestEvent) error {
	collection, err := e.App.FindCollectionByNameOrId(e.Request.PathValue("collection"))
	if err != nil || collection == nil {
		return e.NotFoundError("", err)
	}

	if err := refuseUnmanageable(e, "change", collection); err != nil {
		return err
	}

	appendOnly := collection.AppendOnly

	if err := e.BindBody(collection); err != nil {
		return e.BadRequestError("Failed to load the submitted data due to invalid formatting.", err)
	}

	// and as the change would leave it
	if err := refuseUnmanageable(e, "change", collection); err != nil {
		return err
	}

	event := new(core.CollectionRequestEvent)
	event.RequestEvent = e
	event.Collection = collection

	return event.App.OnCollectionUpdateRequest().Trigger(event, func(e *core.CollectionRequestEvent) error {
		if err := refuseUnmanageable(e.RequestEvent, "change", e.Collection); err != nil {
			return err
		}

		unmarked := appendOnly && !e.Collection.AppendOnly
		if unmarked && !e.HasSuperuserAuth() {
			return e.ForbiddenError(onlySuperuserUnmarks, nil)
		}

		if err := e.App.Save(e.Collection); err != nil {
			// validation failure
			var validationErrors validation.Errors
			if errors.As(err, &validationErrors) {
				return e.BadRequestError("Failed to update collection.", validationErrors)
			}

			// other generic db error
			return e.BadRequestError("Failed to update collection. Raw error: \n"+err.Error(), nil)
		}

		logOrgAdminSchemaChange(e.RequestEvent, "update", e.Collection.Name)
		if unmarked {
			audit(e.RequestEvent, "base: append-only removed", "collection", e.Collection.Name)
		}

		return execAfterSuccessTx(true, e.App, func() error {
			return e.JSON(http.StatusOK, e.Collection)
		})
	})
}

// collectionRotate mints a fresh signing secret for every token the collection
// issues. A secret is server material, so replacing one is a request that
// carries no value; every token already issued stops verifying.
func collectionRotate(e *core.RequestEvent) error {
	collection, err := e.App.FindCollectionByNameOrId(e.Request.PathValue("collection"))
	if err != nil || collection == nil {
		return e.NotFoundError("", err)
	}

	if !collection.IsAuth() {
		return e.BadRequestError("Only auth collections issue tokens.", nil)
	}

	collection.RotateTokenSecrets()

	event := new(core.CollectionRequestEvent)
	event.RequestEvent = e
	event.Collection = collection

	return event.App.OnCollectionUpdateRequest().Trigger(event, func(e *core.CollectionRequestEvent) error {
		if err := e.App.Save(e.Collection); err != nil {
			return e.BadRequestError("Failed to rotate the collection token secrets.", err)
		}

		return execAfterSuccessTx(true, e.App, func() error {
			return e.JSON(http.StatusOK, e.Collection)
		})
	})
}

func collectionDelete(e *core.RequestEvent) error {
	collection, err := e.App.FindCachedCollectionByNameOrId(e.Request.PathValue("collection"))
	if err != nil || collection == nil {
		return e.NotFoundError("", err)
	}

	if err := refuseUnmanageable(e, "delete", collection); err != nil {
		return err
	}
	if collection.AppendOnly {
		return e.ForbiddenError(core.ErrAppendOnly.Error(), nil)
	}

	event := new(core.CollectionRequestEvent)
	event.RequestEvent = e
	event.Collection = collection

	return e.App.OnCollectionDeleteRequest().Trigger(event, func(e *core.CollectionRequestEvent) error {
		if err := e.App.Delete(e.Collection); err != nil {
			msg := "Failed to delete collection"

			// check fo references
			refs, _ := e.App.FindCollectionReferences(e.Collection, e.Collection.Id)
			if len(refs) > 0 {
				names := make([]string, 0, len(refs))
				for ref := range refs {
					names = append(names, ref.Name)
				}
				msg += " probably due to existing reference in " + strings.Join(names, ", ")
			}

			return e.BadRequestError(msg, err)
		}

		logOrgAdminSchemaChange(e.RequestEvent, "delete", e.Collection.Name)

		return execAfterSuccessTx(true, e.App, func() error {
			return e.NoContent(http.StatusNoContent)
		})
	})
}

func collectionTruncate(e *core.RequestEvent) error {
	collection, err := e.App.FindCachedCollectionByNameOrId(e.Request.PathValue("collection"))
	if err != nil || collection == nil {
		return e.NotFoundError("", err)
	}

	if collection.IsView() {
		return e.BadRequestError("View collections cannot be truncated since they don't store their own records.", nil)
	}

	if err := refuseUnmanageable(e, "truncate", collection); err != nil {
		return err
	}

	records, err := truncateAsAllowed(e, collection)
	if err != nil {
		var refusal *router.ApiError
		if errors.As(err, &refusal) {
			return refusal
		}
		return e.BadRequestError("Failed to truncate collection (most likely due to required cascade delete record references).", err)
	}

	audit(e, "base: collection truncated", "collection", collection.Name, "records", records)

	return e.NoContent(http.StatusNoContent)
}

// truncateAsAllowed removes every record of collection, and reports how many,
// only if the caller could delete each one: the collection is not append-only,
// and for all but a superuser its delete rule is not locked and admits every
// record. The count, the rule and the removal are one transaction.
func truncateAsAllowed(e *core.RequestEvent, collection *core.Collection) (int64, error) {
	if collection.AppendOnly {
		return 0, e.ForbiddenError(core.ErrAppendOnly.Error(), nil)
	}

	superuser := e.HasSuperuserAuth()
	if !superuser && collection.DeleteRule == nil {
		return 0, e.ForbiddenError("The collection's delete rule is locked: its records are not yours to delete.", nil)
	}

	info, err := e.RequestInfo()
	if err != nil {
		return 0, err
	}

	var records int64
	err = e.App.RunInTransaction(func(txApp core.App) error {
		records, err = txApp.CountRecords(collection)
		if err != nil {
			return err
		}

		if !superuser && *collection.DeleteRule != "" {
			resolver := core.NewRecordFieldResolver(txApp, collection, info, true)
			expr, err := search.FilterData(*collection.DeleteRule).BuildExpr(resolver)
			if err != nil {
				return err
			}
			query := txApp.RecordQuery(collection).AndWhere(expr)
			if err := resolver.UpdateQuery(query); err != nil {
				return err
			}
			var allowed int64
			if err := query.Select("COUNT(DISTINCT [[" + collection.Name + ".id]])").OrderBy().Row(&allowed); err != nil {
				return err
			}
			if allowed != records {
				return e.ForbiddenError(fmt.Sprintf("The delete rule refuses %d of %d records; nothing was removed.", records-allowed, records), nil)
			}
		}

		return txApp.TruncateCollection(collection)
	})

	return records, err
}

func collectionScaffolds(e *core.RequestEvent) error {
	randomId := security.RandomStringWithAlphabet(10, core.DefaultIdAlphabet) // could be used as part of the default indexes name

	collections := map[string]*core.Collection{
		core.CollectionTypeBase: core.NewBaseCollection("", randomId),
		core.CollectionTypeAuth: core.NewAuthCollection("", randomId),
		core.CollectionTypeView: core.NewViewCollection("", randomId),
	}

	for _, c := range collections {
		c.Id = "" // clear random id
	}

	return e.JSON(http.StatusOK, collections)
}
