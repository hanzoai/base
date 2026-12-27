package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"strconv"
	"strings"

	"github.com/spf13/cast"
	"hanzo.ai/base/tools/dbutils"
	"hanzo.ai/base/tools/inflector"
	"hanzo.ai/base/tools/list"
	"hanzo.ai/base/tools/search"
	"hanzo.ai/base/tools/security"
	"hanzo.ai/dbx"
	"hanzo.ai/orm/query"
)

// maxNestedRels defines the max allowed nested relations depth.
const maxNestedRels = 6

// list of auth filter fields that don't require join with the auth
// collection or any other extra checks to be resolved.
var plainRequestAuthFields = map[string]struct{}{
	"@request.auth." + FieldNameId:              {},
	"@request.auth." + FieldNameCollectionId:    {},
	"@request.auth." + FieldNameCollectionName:  {},
	"@request.auth." + FieldNameEmail:           {},
	"@request.auth." + FieldNameEmailVisibility: {},
	"@request.auth." + FieldNameVerified:        {},
}

// parseAndRun starts a new one-off RecordFieldResolver.Resolve execution.
func parseAndRun(fieldName string, resolver *RecordFieldResolver) (*search.ResolverResult, error) {
	r := runner{
		fieldName: fieldName,
		resolver:  resolver,
	}

	return r.run()
}

type runner struct {
	used      bool                 // indicates whether the runner was already executed
	resolver  *RecordFieldResolver // resolver is the shared expression fields resolver
	fieldName string               // the name of the single field expression the runner is responsible for

	// shared processing state
	// ---------------------------------------------------------------
	singleProp                 [1]string                  // stack backing for single-segment field names
	activeProps                []string                   // holds the active props that remains to be processed
	activeCollectionName       string                     // the last used collection name
	activeTableAlias           string                     // the last used table alias
	nullifyMisingField         bool                       // indicating whether to return null on missing field or return an error
	withMultiMatch             bool                       // indicates whether to attach a MultiMatchSubquery condition to the ResolverResult
	multiMatchActiveTableAlias string                     // the last used multi-match table alias
	multiMatch                 *search.MultiMatchSubquery // lazily initialized multi-match subquery expression
}

func (r *runner) ensureMultiMatch() *search.MultiMatchSubquery {
	if r.multiMatch == nil {
		baseTableAlias := r.resolver.baseCollectionAlias
		if baseTableAlias == "" {
			baseTableAlias = inflector.Columnify(r.resolver.baseCollection.Name)
		}
		mmAlias := "__mm_" + baseTableAlias
		r.multiMatch = &search.MultiMatchSubquery{
			TargetTableAlias: baseTableAlias,
			FromTableName:    inflector.Columnify(r.resolver.baseCollection.Name),
			FromTableAlias:   mmAlias,
			Params:           dbx.Params{},
		}
		if r.multiMatchActiveTableAlias == "" {
			r.multiMatchActiveTableAlias = mmAlias
		}
	}
	return r.multiMatch
}

func (r *runner) run() (*search.ResolverResult, error) {
	if r.used {
		return nil, errors.New("the runner was already used")
	}

	if r.resolver.useDefaultAllowedFields {
		if !matchesDefaultAllowedRecordField(r.fieldName) {
			return nil, fmt.Errorf("failed to resolve field %q", r.fieldName)
		}
	} else if len(r.resolver.allowedFields) > 0 && !list.ExistInSliceWithRegex(r.fieldName, r.resolver.allowedFields) {
		return nil, fmt.Errorf("failed to resolve field %q", r.fieldName)
	}

	defer func() {
		r.used = true
	}()

	r.prepare()

	// check for @collection field (aka. non-relational join)
	// must be in the format "@collection.COLLECTION_NAME.FIELD[.FIELD2....]"
	if r.activeProps[0] == "@collection" {
		return r.processCollectionField()
	}

	if r.activeProps[0] == "@request" {
		// @todo consider returning an error instead?
		if r.resolver.requestInfo == nil {
			return &search.ResolverResult{Identifier: "NULL"}, nil
		}

		if strings.HasPrefix(r.fieldName, "@request.auth.") {
			return r.processRequestAuthField()
		}

		totalProps := len(r.activeProps)

		if strings.HasPrefix(r.fieldName, "@request.body.") && totalProps > 2 {
			name, modifier, err := splitModifier(r.activeProps[2])
			if err != nil {
				return nil, err
			}

			bodyField := r.resolver.baseCollection.Fields.GetByName(name)
			if bodyField == nil {
				return r.resolver.resolveStaticRequestField(r.activeProps[1:]...)
			}

			// check for body relation field
			if bodyField.Type() == FieldTypeRelation && totalProps > 3 {
				return r.processRequestBodyRelationField(bodyField)
			}

			if totalProps == 3 { // aka. last prop
				switch modifier {
				case eachModifier:
					return r.processRequestBodyEachModifier(bodyField)
				case lengthModifier:
					return r.processRequestBodyLengthModifier(bodyField)
				case lowerModifier:
					return r.processRequestBodyLowerModifier(bodyField)
				case changedModifier:
					return r.processRequestBodyChangedModifier(bodyField)
				}
			}
		}

		// some other @request.* static field
		return r.resolver.resolveStaticRequestField(r.activeProps[1:]...)
	}

	// regular field
	return r.processActiveProps()
}

func (r *runner) prepare() {
	if strings.IndexByte(r.fieldName, '.') < 0 {
		r.singleProp[0] = r.fieldName
		r.activeProps = r.singleProp[:]
	} else {
		r.activeProps = strings.Split(r.fieldName, ".")
	}

	r.activeCollectionName = r.resolver.baseCollection.Name
	if r.resolver.baseCollectionAlias == "" {
		r.activeTableAlias = inflector.Columnify(r.activeCollectionName)
	} else {
		r.activeTableAlias = r.resolver.baseCollectionAlias
	}

	// enable the ignore flag for missing @request.* fields for backward
	// compatibility and consistency with all @request.* filter fields and types
	r.nullifyMisingField = r.activeProps[0] == "@request"
	r.withMultiMatch = false
}

func (r *runner) processCollectionField() (*search.ResolverResult, error) {
	if len(r.activeProps) < 3 {
		return nil, fmt.Errorf("invalid @collection field path in %q", r.fieldName)
	}

	// nameOrId or nameOrId:alias
	collectionParts := strings.SplitN(r.activeProps[1], ":", 2)

	collection, err := r.resolver.loadCollection(collectionParts[0])
	if err != nil {
		return nil, fmt.Errorf("failed to load collection %q from field path %q", r.activeProps[1], r.fieldName)
	}

	r.activeCollectionName = collection.Name

	if len(collectionParts) == 2 && collectionParts[1] != "" {
		r.activeTableAlias = inflector.Columnify("__collection_alias_"+collectionParts[1]) + r.resolver.joinAliasSuffix
	} else {
		r.activeTableAlias = inflector.Columnify("__collection_"+r.activeCollectionName) + r.resolver.joinAliasSuffix
	}

	r.withMultiMatch = true

	// join the collection to the main query
	err = r.resolver.registerJoin(inflector.Columnify(collection.Name), r.activeTableAlias, nil)
	if err != nil {
		return nil, err
	}

	// join the collection to the multi-match subquery
	mm := r.ensureMultiMatch()
	r.multiMatchActiveTableAlias = "__mm_" + r.activeTableAlias
	mm.Joins = append(mm.Joins, &search.Join{
		TableName:  inflector.Columnify(collection.Name),
		TableAlias: r.multiMatchActiveTableAlias,
	})

	// leave only the collection fields
	// aka. @collection.someCollection.fieldA.fieldB -> fieldA.fieldB
	r.activeProps = r.activeProps[2:]

	return r.processActiveProps()
}

func (r *runner) processRequestAuthField() (*search.ResolverResult, error) {
	if r.resolver.requestInfo == nil || r.resolver.requestInfo.Auth == nil || r.resolver.requestInfo.Auth.Collection() == nil ||
		(IsVisitor(r.resolver.requestInfo.Auth) && !r.resolver.baseCollection.AdmitsVisitors()) {
		// Nobody is signed in, so a comparison against this identity matches no
		// row — which is the whole point of `owner = @request.auth.id` and what
		// Postgres answers, where `owner = NULL` is NULL and NULL is not true.
		//
		// A visitor is nobody too, wherever the rule is of a collection that does
		// not admit visitors: one it joins through a relation, expands, or names
		// with @collection. The routes refuse a visitor such a collection
		// outright, and this keeps a rule another collection states from seeing
		// one as anything more than a guest.
		//
		// The identifier alone cannot say that: `NULL` reads as an EMPTY
		// identifier to the filter compiler, and equality against an empty
		// identifier is rewritten so that a missing value can still be compared.
		// So it is stated on the built comparison instead, which settles it for
		// every operator at once: `!=` against an absent identity excludes
		// everything too, exactly as `owner <> NULL` does.
		return &search.ResolverResult{
			Identifier: "NULL",
			AfterBuild: func(query.Expression) query.Expression {
				return query.NewExp("0=1")
			},
		}, nil
	}

	// plain auth field
	// ---
	if _, ok := plainRequestAuthFields[r.fieldName]; ok {
		return r.resolver.resolveStaticRequestField(r.activeProps[1:]...)
	}

	// The caller's authority in its org is the verified token's to say and no
	// stored row's: a user allowed to write its own record could otherwise
	// grant it to itself. A saved auth record therefore administers no org and
	// holds no role in one.
	if len(r.activeProps) == 3 && !r.resolver.requestInfo.Auth.IsNew() {
		name, _, _ := strings.Cut(r.activeProps[2], ":") // any modifier reads the same column
		switch name {
		case FieldNameAuthAdmin:
			return &search.ResolverResult{Identifier: "FALSE"}, nil
		case FieldNameAuthRole:
			return &search.ResolverResult{Identifier: "''"}, nil
		}
	}

	// An auth record IAM vouched for is minted for the request and never saved
	// (apis resolveJWKSToken), so there is no row to join: its own fields — the
	// org it acts in, whether it administers that org, its role there — are
	// read off the record itself. Joining would compare against NULL and every
	// rule that asks one of them would quietly match nothing.
	if r.resolver.requestInfo.Auth.IsNew() && len(r.activeProps) == 3 {
		return r.resolver.resolveStaticRequestField(r.activeProps[1:]...)
	}

	// resolve the auth collection field
	// ---
	collection := r.resolver.requestInfo.Auth.Collection()

	r.activeCollectionName = collection.Name
	r.activeTableAlias = "__auth_" + inflector.Columnify(r.activeCollectionName) + r.resolver.joinAliasSuffix

	// join the auth collection to the main query
	err := r.resolver.registerJoin(
		inflector.Columnify(r.activeCollectionName),
		r.activeTableAlias,
		dbx.HashExp{
			// aka. __auth_users.id = :userId
			(r.activeTableAlias + ".id"): r.resolver.requestInfo.Auth.Id,
		},
	)
	if err != nil {
		return nil, err
	}

	// join the auth collection to the multi-match subquery
	mm := r.ensureMultiMatch()
	r.multiMatchActiveTableAlias = "__mm_" + r.activeTableAlias
	mm.Joins = append(
		mm.Joins,
		&search.Join{
			TableName:  inflector.Columnify(r.activeCollectionName),
			TableAlias: r.multiMatchActiveTableAlias,
			On: dbx.HashExp{
				(r.multiMatchActiveTableAlias + ".id"): r.resolver.requestInfo.Auth.Id,
			},
		},
	)

	// leave only the auth relation fields
	// aka. @request.auth.fieldA.fieldB -> fieldA.fieldB
	r.activeProps = r.activeProps[2:]

	return r.processActiveProps()
}

// note: nil value is returned as empty slice
func toSlice(value any) []any {
	if value == nil {
		return []any{}
	}

	rv := reflect.ValueOf(value)

	kind := rv.Kind()
	if kind != reflect.Slice && kind != reflect.Array {
		return []any{value}
	}

	rvLen := rv.Len()

	result := make([]interface{}, rvLen)

	for i := 0; i < rvLen; i++ {
		result[i] = rv.Index(i).Interface()
	}

	return result
}

func (r *runner) processRequestBodyChangedModifier(bodyField Field) (*search.ResolverResult, error) {
	name := bodyField.GetName()

	alias := search.FilterData(fmt.Sprintf("@request.body.%s:isset = true && @request.body.%s != %s", name, name, name))

	aliasExpr, err := alias.BuildExpr(r.resolver)
	if err != nil {
		return nil, err
	}

	placeholder := "@changed@" + name + security.PseudorandomString(8)

	result := &search.ResolverResult{
		Identifier:   placeholder,
		NullFallback: search.NullFallbackDisabled,
		AfterBuild: func(expr dbx.Expression) dbx.Expression {
			return &replaceWithExpression{
				placeholder: placeholder,
				old:         expr,
				new:         aliasExpr,
			}
		},
	}

	return result, nil
}

func (r *runner) processRequestBodyLowerModifier(bodyField Field) (*search.ResolverResult, error) {
	rawValue := cast.ToString(r.resolver.requestInfo.Body[bodyField.GetName()])

	placeholder := "infoLower" + bodyField.GetName() + security.PseudorandomString(8)

	result := &search.ResolverResult{
		Identifier: "LOWER({:" + placeholder + "})",
		Params:     dbx.Params{placeholder: rawValue},
	}

	return result, nil
}

func (r *runner) processRequestBodyLengthModifier(bodyField Field) (*search.ResolverResult, error) {
	if _, ok := bodyField.(MultiValuer); !ok {
		return nil, fmt.Errorf("field %q doesn't support multivalue operations", bodyField.GetName())
	}

	bodyItems := toSlice(r.resolver.requestInfo.Body[bodyField.GetName()])

	result := &search.ResolverResult{
		Identifier: strconv.Itoa(len(bodyItems)),
	}

	return result, nil
}

func (r *runner) processRequestBodyEachModifier(bodyField Field) (*search.ResolverResult, error) {
	multiValuer, ok := bodyField.(MultiValuer)
	if !ok {
		return nil, fmt.Errorf("field %q doesn't support multivalue operations", bodyField.GetName())
	}

	bodyItems := toSlice(r.resolver.requestInfo.Body[bodyField.GetName()])
	bodyItemsRaw, err := json.Marshal(bodyItems)
	if err != nil {
		return nil, fmt.Errorf("cannot serialize the data for field %q", r.activeProps[2])
	}

	placeholder := "dataEach" + security.PseudorandomString(8)
	cleanFieldName := inflector.Columnify(bodyField.GetName())
	jeTable := r.resolver.app.Dialect().Each("{:" + placeholder + "}")
	jeAlias := "__dataEach_je_" + cleanFieldName + r.resolver.joinAliasSuffix

	err = r.resolver.registerJoin(jeTable, jeAlias, nil)
	if err != nil {
		return nil, err
	}

	result := &search.ResolverResult{
		Identifier: fmt.Sprintf("[[%s.value]]", jeAlias),
		Params:     dbx.Params{placeholder: string(bodyItemsRaw)},
	}

	if multiValuer.IsMultiple() {
		r.withMultiMatch = true
	}

	if r.withMultiMatch {
		placeholder2 := "mm" + placeholder
		jeTable2 := r.resolver.app.Dialect().Each("{:" + placeholder2 + "}")
		jeAlias2 := "__mm_" + jeAlias

		mm := r.ensureMultiMatch()
		mm.Joins = append(mm.Joins, &search.Join{
			TableName:  jeTable2,
			TableAlias: jeAlias2,
		})
		mm.Params[placeholder2] = string(bodyItemsRaw)
		mm.ValueIdentifier = fmt.Sprintf("[[%s.value]]", jeAlias2)

		result.MultiMatchSubQuery = mm
	}

	return result, nil
}

func (r *runner) processRequestBodyRelationField(bodyField Field) (*search.ResolverResult, error) {
	relField, ok := bodyField.(*RelationField)
	if !ok {
		return nil, fmt.Errorf("failed to initialize data relation field %q", bodyField.GetName())
	}

	dataRelCollection, err := r.resolver.loadCollection(relField.CollectionId)
	if err != nil {
		return nil, fmt.Errorf("failed to load collection %q from data field %q", relField.CollectionId, relField.Name)
	}

	var dataRelIds []string
	if r.resolver.requestInfo != nil && len(r.resolver.requestInfo.Body) != 0 {
		dataRelIds = list.ToUniqueStringSlice(r.resolver.requestInfo.Body[relField.Name])
	}
	if len(dataRelIds) == 0 {
		return &search.ResolverResult{Identifier: "NULL"}, nil
	}

	r.activeCollectionName = dataRelCollection.Name
	r.activeTableAlias = inflector.Columnify("__data_"+dataRelCollection.Name+"_"+relField.Name) + r.resolver.joinAliasSuffix

	// join the data rel collection to the main collection
	err = r.resolver.registerJoin(
		r.activeCollectionName,
		r.activeTableAlias,
		dbx.In(
			fmt.Sprintf("[[%s.id]]", r.activeTableAlias),
			list.ToInterfaceSlice(dataRelIds)...,
		),
	)
	if err != nil {
		return nil, err
	}

	if relField.IsMultiple() {
		r.withMultiMatch = true
	}

	// join the data rel collection to the multi-match subquery
	mm := r.ensureMultiMatch()
	r.multiMatchActiveTableAlias = "__mm_" + r.activeTableAlias
	mm.Joins = append(
		mm.Joins,
		&search.Join{
			TableName:  r.activeCollectionName,
			TableAlias: r.multiMatchActiveTableAlias,
			On: dbx.In(
				fmt.Sprintf("[[%s.id]]", r.multiMatchActiveTableAlias),
				list.ToInterfaceSlice(dataRelIds)...,
			),
		},
	)

	// leave only the data relation fields
	// aka. @request.body.someRel.fieldA.fieldB -> fieldA.fieldB
	r.activeProps = r.activeProps[3:]

	return r.processActiveProps()
}

var viaRegex = regexp.MustCompile(`^(\w+)_via_(\w+)$`)

// @todo refactor and abstract lastProp processing with the support of field plugins
func (r *runner) processActiveProps() (*search.ResolverResult, error) {
	totalProps := len(r.activeProps)

	for i, prop := range r.activeProps {
		collection, err := r.resolver.loadCollection(r.activeCollectionName)
		if err != nil {
			return nil, fmt.Errorf("failed to resolve field %q", prop)
		}

		// last prop
		if i == totalProps-1 {
			return r.finalizeActivePropsProcessing(collection, prop, i)
		}

		field := collection.Fields.GetByName(prop)

		if field != nil && field.GetHidden() && !r.resolver.allowHiddenFields {
			return nil, fmt.Errorf("non-filterable field %q", prop)
		}

		// @todo consider moving to the finalizer and converting to "JSONExtractable" interface with optional extra validation for the remaining props?
		// a composite value names its parts, so a path reaching for a part it
		// does not have is a mistake to report rather than a NULL to compare
		if field != nil && IsComposite(field) && !HasPart(field, r.activeProps[i+1]) {
			return nil, fmt.Errorf("field %q has no part %q", prop, r.activeProps[i+1])
		}

		// json, geoPoint or composite field -> treat the rest of the props as json path
		if field != nil && (field.Type() == FieldTypeJSON || field.Type() == FieldTypeGeoPoint || IsComposite(field)) {
			var jsonPath strings.Builder
			for j, p := range r.activeProps[i+1:] {
				if _, err := strconv.Atoi(p); err == nil {
					jsonPath.WriteString("[")
					jsonPath.WriteString(inflector.Columnify(p))
					jsonPath.WriteString("]")
				} else {
					if j > 0 {
						jsonPath.WriteString(".")
					}
					jsonPath.WriteString(inflector.Columnify(p))
				}
			}
			jsonPathStr := jsonPath.String()

			result := &search.ResolverResult{
				NullFallback: search.NullFallbackDisabled,
				Extracted:    true,
				Identifier:   dbutils.JSONExtract(r.resolver.app.Dialect(), r.activeTableAlias+"."+inflector.Columnify(prop), jsonPathStr),
			}

			if r.withMultiMatch {
				mm := r.ensureMultiMatch()
				mm.ValueIdentifier = dbutils.JSONExtract(r.resolver.app.Dialect(), r.multiMatchActiveTableAlias+"."+inflector.Columnify(prop), jsonPathStr)
				result.MultiMatchSubQuery = mm
			}

			return result, nil
		}

		if i >= maxNestedRels {
			return nil, fmt.Errorf("max nested relations reached for field %q", prop)
		}

		// check for back relation (eg. yourCollection_via_yourRelField)
		// -----------------------------------------------------------
		if field == nil {
			parts := viaRegex.FindStringSubmatch(prop)
			if len(parts) != 3 {
				if r.nullifyMisingField {
					return &search.ResolverResult{Identifier: "NULL"}, nil
				}
				return nil, fmt.Errorf("failed to resolve field %q", prop)
			}

			backCollection, err := r.resolver.loadCollection(parts[1])
			if err != nil {
				if r.nullifyMisingField {
					return &search.ResolverResult{Identifier: "NULL"}, nil
				}
				return nil, fmt.Errorf("failed to load back relation field %q collection", prop)
			}

			backField := backCollection.Fields.GetByName(parts[2])
			if backField == nil {
				if r.nullifyMisingField {
					return &search.ResolverResult{Identifier: "NULL"}, nil
				}
				return nil, fmt.Errorf("missing back relation field %q", parts[2])
			}

			if backField.Type() != FieldTypeRelation {
				if r.nullifyMisingField {
					return &search.ResolverResult{Identifier: "NULL"}, nil
				}
				return nil, fmt.Errorf("invalid back relation field %q", parts[2])
			}

			if backField.GetHidden() && !r.resolver.allowHiddenFields {
				return nil, fmt.Errorf("non-filterable back relation field %q", backField.GetName())
			}

			backRelField, ok := backField.(*RelationField)
			if !ok {
				return nil, fmt.Errorf("failed to initialize back relation field %q", backField.GetName())
			}
			if backRelField.CollectionId != collection.Id {
				// https://hanzo.ai/base/discussions/6590#discussioncomment-12496581
				if r.nullifyMisingField {
					return &search.ResolverResult{Identifier: "NULL"}, nil
				}
				return nil, fmt.Errorf("invalid collection reference of a back relation field %q", backField.GetName())
			}

			// join the back relation to the main query
			// ---
			cleanProp := inflector.Columnify(prop)
			cleanBackFieldName := inflector.Columnify(backRelField.Name)

			newTableAlias := r.activeTableAlias + "_" + cleanProp + r.resolver.joinAliasSuffix
			newCollectionName := inflector.Columnify(backCollection.Name)

			isBackRelMultiple := backRelField.IsMultiple()

			if !isBackRelMultiple {
				err := r.resolver.registerJoin(
					newCollectionName,
					newTableAlias,
					dbx.NewExp(fmt.Sprintf("[[%s.%s]] = [[%s.id]]", newTableAlias, cleanBackFieldName, r.activeTableAlias)),
				)
				if err != nil {
					return nil, err
				}
			} else {
				jeAlias := "__je_" + newTableAlias
				err := r.resolver.registerJoin(
					newCollectionName,
					newTableAlias,
					dbx.NewExp(fmt.Sprintf(
						"[[%s.id]] IN (SELECT [[%s.value]] FROM %s {{%s}})",
						r.activeTableAlias,
						jeAlias,
						dbutils.JSONEach(r.resolver.app.Dialect(), newTableAlias+"."+cleanBackFieldName),
						jeAlias,
					)),
				)
				if err != nil {
					return nil, err
				}
			}

			r.activeCollectionName = newCollectionName
			r.activeTableAlias = newTableAlias
			// ---

			// join the back relation to the multi-match subquery
			// ---
			if isBackRelMultiple {
				r.withMultiMatch = true // enable multimatch if not already
			} else if !r.withMultiMatch {
				// additionally check if the rel field has a single column unique index;
				// if not - apply a multi-match check
				_, hasUniqueIndex := dbutils.FindSingleColumnUniqueIndex(backCollection.Indexes, backRelField.Name)
				r.withMultiMatch = !hasUniqueIndex
			}

			mm := r.ensureMultiMatch()
			newTableAlias2 := r.multiMatchActiveTableAlias + "_" + cleanProp + r.resolver.joinAliasSuffix

			if !isBackRelMultiple {
				mm.Joins = append(
					mm.Joins,
					&search.Join{
						TableName:  newCollectionName,
						TableAlias: newTableAlias2,
						On:         dbx.NewExp(fmt.Sprintf("[[%s.%s]] = [[%s.id]]", newTableAlias2, cleanBackFieldName, r.multiMatchActiveTableAlias)),
					},
				)
			} else {
				jeAlias2 := "__je_" + newTableAlias2
				mm.Joins = append(
					mm.Joins,
					&search.Join{
						TableName:  newCollectionName,
						TableAlias: newTableAlias2,
						On: dbx.NewExp(fmt.Sprintf(
							"[[%s.id]] IN (SELECT [[%s.value]] FROM %s {{%s}})",
							r.multiMatchActiveTableAlias,
							jeAlias2,
							dbutils.JSONEach(r.resolver.app.Dialect(), newTableAlias2+"."+cleanBackFieldName),
							jeAlias2,
						)),
					},
				)
			}

			r.multiMatchActiveTableAlias = newTableAlias2
			// ---

			continue
		}
		// -----------------------------------------------------------

		// check for direct relation
		if field.Type() != FieldTypeRelation {
			return nil, fmt.Errorf("field %q is not a valid relation", prop)
		}

		// join the relation to the main query
		// ---
		relField, ok := field.(*RelationField)
		if !ok {
			return nil, fmt.Errorf("failed to initialize relation field %q", prop)
		}

		relCollection, relErr := r.resolver.loadCollection(relField.CollectionId)
		if relErr != nil {
			return nil, fmt.Errorf("failed to load field %q collection", prop)
		}

		// "id" lookups optimization for single relations to avoid unnecessary joins,
		// aka. "user.id" and "user" should produce the same query identifier
		if !relField.IsMultiple() &&
			// the penultimate prop is "id"
			i == totalProps-2 && r.activeProps[i+1] == FieldNameId {
			return r.finalizeActivePropsProcessing(collection, relField.Name, i)
		}

		cleanFieldName := inflector.Columnify(relField.Name)
		prefixedFieldName := r.activeTableAlias + "." + cleanFieldName
		newTableAlias := r.activeTableAlias + "_" + cleanFieldName + r.resolver.joinAliasSuffix
		newCollectionName := relCollection.Name

		if !relField.IsMultiple() {
			err := r.resolver.registerJoin(
				inflector.Columnify(newCollectionName),
				newTableAlias,
				dbx.NewExp(fmt.Sprintf("[[%s.id]] = [[%s]]", newTableAlias, prefixedFieldName)),
			)
			if err != nil {
				return nil, err
			}
		} else {
			jeAlias := "__je_" + newTableAlias

			err := r.resolver.registerJoin(dbutils.JSONEach(r.resolver.app.Dialect(), prefixedFieldName), jeAlias, nil)
			if err != nil {
				return nil, err
			}

			err = r.resolver.registerJoin(
				inflector.Columnify(newCollectionName),
				newTableAlias,
				dbx.NewExp(fmt.Sprintf("[[%s.id]] = [[%s.value]]", newTableAlias, jeAlias)),
			)
			if err != nil {
				return nil, err
			}
		}

		r.activeCollectionName = newCollectionName
		r.activeTableAlias = newTableAlias
		// ---

		// join the relation to the multi-match subquery
		// ---
		if relField.IsMultiple() {
			r.withMultiMatch = true // enable multimatch if not already
		}

		mm := r.ensureMultiMatch()
		newTableAlias2 := r.multiMatchActiveTableAlias + "_" + cleanFieldName
		prefixedFieldName2 := r.multiMatchActiveTableAlias + "." + cleanFieldName

		if !relField.IsMultiple() {
			mm.Joins = append(
				mm.Joins,
				&search.Join{
					TableName:  inflector.Columnify(newCollectionName),
					TableAlias: newTableAlias2,
					On:         dbx.NewExp(fmt.Sprintf("[[%s.id]] = [[%s]]", newTableAlias2, prefixedFieldName2)),
				},
			)
		} else {
			jeAlias2 := r.multiMatchActiveTableAlias + "_" + cleanFieldName + "_je"
			mm.Joins = append(
				mm.Joins,
				&search.Join{
					TableName:  dbutils.JSONEach(r.resolver.app.Dialect(), prefixedFieldName2),
					TableAlias: jeAlias2,
				},
				&search.Join{
					TableName:  inflector.Columnify(newCollectionName),
					TableAlias: newTableAlias2,
					On:         dbx.NewExp(fmt.Sprintf("[[%s.id]] = [[%s.value]]", newTableAlias2, jeAlias2)),
				},
			)
		}

		r.multiMatchActiveTableAlias = newTableAlias2
		// ---
	}

	return nil, fmt.Errorf("failed to resolve field %q", r.fieldName)
}

func (r *runner) finalizeActivePropsProcessing(collection *Collection, prop string, propDepth int) (*search.ResolverResult, error) {
	name, modifier, err := splitModifier(prop)
	if err != nil {
		return nil, err
	}

	field := collection.Fields.GetByName(name)
	if field == nil {
		if r.nullifyMisingField {
			return &search.ResolverResult{Identifier: "NULL"}, nil
		}
		return nil, fmt.Errorf("unknown field %q", name)
	}

	if field.GetHidden() && !r.resolver.allowHiddenFields {
		return nil, fmt.Errorf("non-filterable field %q", name)
	}

	multvaluer, isMultivaluer := field.(MultiValuer)

	cleanFieldName := inflector.Columnify(field.GetName())

	// arrayable fields with ":length" modifier
	// -------------------------------------------------------
	if modifier == lengthModifier && isMultivaluer {
		jePair := r.activeTableAlias + "." + cleanFieldName

		result := &search.ResolverResult{
			Identifier: dbutils.JSONArrayLength(r.resolver.app.Dialect(), jePair),
		}

		if r.withMultiMatch {
			mm := r.ensureMultiMatch()
			jePair2 := r.multiMatchActiveTableAlias + "." + cleanFieldName
			mm.ValueIdentifier = dbutils.JSONArrayLength(r.resolver.app.Dialect(), jePair2)
			result.MultiMatchSubQuery = mm
		}

		return result, nil
	}

	// arrayable fields with ":each" modifier
	// -------------------------------------------------------
	if modifier == eachModifier && isMultivaluer {
		jePair := r.activeTableAlias + "." + cleanFieldName
		jeAlias := "__je_" + r.activeTableAlias + "_" + cleanFieldName + r.resolver.joinAliasSuffix

		err := r.resolver.registerJoin(dbutils.JSONEach(r.resolver.app.Dialect(), jePair), jeAlias, nil)
		if err != nil {
			return nil, err
		}

		result := &search.ResolverResult{
			Identifier: fmt.Sprintf("[[%s.value]]", jeAlias),
		}

		if multvaluer.IsMultiple() {
			r.withMultiMatch = true
		}

		if r.withMultiMatch {
			mm := r.ensureMultiMatch()
			jePair2 := r.multiMatchActiveTableAlias + "." + cleanFieldName
			jeAlias2 := "__je_" + r.multiMatchActiveTableAlias + "_" + cleanFieldName + r.resolver.joinAliasSuffix

			mm.Joins = append(mm.Joins, &search.Join{
				TableName:  dbutils.JSONEach(r.resolver.app.Dialect(), jePair2),
				TableAlias: jeAlias2,
			})
			mm.ValueIdentifier = fmt.Sprintf("[[%s.value]]", jeAlias2)

			result.MultiMatchSubQuery = mm
		}

		return result, nil
	}

	// default
	// -------------------------------------------------------
	result := &search.ResolverResult{
		Identifier: "[[" + r.activeTableAlias + "." + cleanFieldName + "]]",
	}

	if r.withMultiMatch {
		mm := r.ensureMultiMatch()
		mm.ValueIdentifier = "[[" + r.multiMatchActiveTableAlias + "." + cleanFieldName + "]]"
		result.MultiMatchSubQuery = mm
	}

	// allow querying only auth records with emails marked as public
	if EmailGated(collection, field) && !r.resolver.allowHiddenFields {
		result.AfterBuild = func(expr dbx.Expression) dbx.Expression {
			return dbx.Enclose(dbx.And(expr, dbx.NewExp(fmt.Sprintf(
				"[[%s.%s]] = TRUE",
				r.activeTableAlias,
				FieldNameEmailVisibility,
			))))
		}
	}

	// wrap in json_extract to ensure that top-level primitives
	// stored as json work correctly when compared to their SQL equivalent
	// (https://hanzo.ai/base/issues/4068)
	//
	// A composite value is a JSON document too, read the same way: as text, so a
	// whole-value comparison with null is IS NULL and a LIKE compares text on
	// every engine (PostgreSQL refuses `jsonb = ''` and `jsonb LIKE`).
	if field.Type() == FieldTypeJSON || IsComposite(field) {
		result.NullFallback = search.NullFallbackDisabled
		result.Extracted = true
		result.Identifier = dbutils.JSONExtract(r.resolver.app.Dialect(), r.activeTableAlias+"."+cleanFieldName, "")
		if r.withMultiMatch {
			r.multiMatch.ValueIdentifier = dbutils.JSONExtract(r.resolver.app.Dialect(), r.multiMatchActiveTableAlias+"."+cleanFieldName, "")
		}
	}

	// A number or a boolean is a typed column on a server engine, which refuses to
	// compare it with the empty string the null fallback compares text with
	// (`numeric = ''` is an error there, not false). Its emptiness is NULL.
	if !LocalDatabase(r.resolver.app.Dialect()) && (field.Type() == FieldTypeNumber || field.Type() == FieldTypeBool) {
		result.NullFallback = search.NullFallbackDisabled
	}

	// account for the ":lower" modifier
	if modifier == lowerModifier {
		result.Identifier = "LOWER(" + result.Identifier + ")"
		if r.withMultiMatch {
			r.multiMatch.ValueIdentifier = "LOWER(" + r.multiMatch.ValueIdentifier + ")"
		}
	}

	return result, nil
}
