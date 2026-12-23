package model

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/syllik/deep-dark-factory/schemas"
)

// ErrInvalidResult marks a role result that fails to parse or to validate
// against its schema.
var ErrInvalidResult = errors.New("invalid role result")

// ResultSchemaID returns the schema ID of the role result of kind.
func ResultSchemaID(kind ResultKind) (SchemaID, error) {
	switch kind {
	case ResultKindPlanner:
		return SchemaIDPlannerResult, nil
	case ResultKindExecutor:
		return SchemaIDExecutorResult, nil
	case ResultKindReviewer:
		return SchemaIDReviewerResult, nil
	}
	return "", fmt.Errorf("result schema id: unknown result kind %q", kind)
}

func resultSchemaFile(kind ResultKind) (string, error) {
	switch kind {
	case ResultKindPlanner:
		return "planner.result.json", nil
	case ResultKindExecutor:
		return "executor.result.json", nil
	case ResultKindReviewer:
		return "reviewer.result.json", nil
	}
	return "", fmt.Errorf("result schema file: unknown result kind %q", kind)
}

// ResultValidator validates role results against the embedded schemas.
type ResultValidator struct {
	schemas map[ResultKind]*jsonschema.Schema
}

// NewResultValidator compiles the role-result schemas from schemas.FS. Each
// schema is registered under a fixed mem:///schemas/ URL and the compiler's
// loader loads nothing, so no reference is read from disk or network; the
// draft 2020-12 meta-schema comes from the library's embedded copy.
func NewResultValidator() (*ResultValidator, error) {
	kinds := []ResultKind{ResultKindPlanner, ResultKindExecutor, ResultKindReviewer}
	c := jsonschema.NewCompiler()
	c.UseLoader(jsonschema.SchemeURLLoader{})
	urls := make(map[ResultKind]string, len(kinds))
	for _, kind := range kinds {
		name, err := resultSchemaFile(kind)
		if err != nil {
			return nil, err
		}
		raw, err := fs.ReadFile(schemas.FS(), name)
		if err != nil {
			return nil, fmt.Errorf("read schema %s: %w", name, err)
		}
		doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
		if err != nil {
			return nil, fmt.Errorf("parse schema %s: %w", name, err)
		}
		url := "mem:///schemas/" + name
		if err := c.AddResource(url, doc); err != nil {
			return nil, fmt.Errorf("add schema %s: %w", name, err)
		}
		urls[kind] = url
	}
	v := &ResultValidator{schemas: make(map[ResultKind]*jsonschema.Schema, len(kinds))}
	for kind, url := range urls {
		sch, err := c.Compile(url)
		if err != nil {
			return nil, fmt.Errorf("compile schema %s: %w", url, err)
		}
		v.schemas[kind] = sch
	}
	return v, nil
}

// Validate checks that data is exactly one JSON value valid for kind. A result
// with a duplicate member at any depth is refused, because the schema check
// and a decoder would not read the same value. For a reviewer result it also
// rejects a duplicate finding id and a duplicate non-empty finding priorId;
// checks against the prior review are made elsewhere. A parse or validation
// failure wraps ErrInvalidResult; an unknown kind is an error. The error text
// never quotes the result, not even a property name or an id: it names only
// schema locations and finding positions, so callers may log it.
func (v *ResultValidator) Validate(kind ResultKind, data []byte) error {
	sch, ok := v.schemas[kind]
	if !ok {
		return fmt.Errorf("validate result: unknown result kind %q", kind)
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("parse %s result: %w: not exactly one JSON value", kind, ErrInvalidResult)
	}
	// The syntax is valid here, so only a duplicate name is left to fail. The
	// error of jsontext would quote that name.
	if !jsontext.Value(data).IsValid(jsontext.AllowInvalidUTF8(true)) {
		return fmt.Errorf("parse %s result: %w: duplicate member", kind, ErrInvalidResult)
	}
	if err := sch.Validate(doc); err != nil {
		return fmt.Errorf("validate %s result: %w: %s", kind, ErrInvalidResult, schemaFailure(err))
	}
	if kind == ResultKindReviewer {
		if err := checkFindingIDs(data); err != nil {
			return fmt.Errorf("validate %s result: %w: %w", kind, ErrInvalidResult, err)
		}
	}
	return nil
}

// maxSchemaLocations bounds the schema locations one error names.
const maxSchemaLocations = 5

// schemaFailure describes a schema validation error by the failing locations
// of DDF's own schema, sorted because the library visits object members in map
// order. The library's error text, instance locations and error-kind fields
// quote the validated value, so none of them is used.
func schemaFailure(err error) string {
	var ve *jsonschema.ValidationError
	if !errors.As(err, &ve) {
		return "schema validation failed"
	}
	locs := schemaLocations(ve, nil)
	slices.Sort(locs)
	locs = slices.Compact(locs)
	more := ""
	if n := len(locs) - maxSchemaLocations; n > 0 {
		locs, more = locs[:maxSchemaLocations], fmt.Sprintf(" and %d more", n)
	}
	return "schema rule " + strings.Join(locs, ", ") + more
}

// schemaLocations appends the schema location of every leaf of e to locs.
func schemaLocations(e *jsonschema.ValidationError, locs []string) []string {
	if len(e.Causes) > 0 {
		for _, c := range e.Causes {
			locs = schemaLocations(c, locs)
		}
		return locs
	}
	_, fragment, _ := strings.Cut(e.SchemaURL, "#")
	loc := "#" + fragment
	for _, token := range e.ErrorKind.KeywordPath() {
		loc += "/" + token
	}
	return append(locs, loc)
}

// checkFindingIDs reports a duplicate finding id or a duplicate non-empty
// priorId in a schema-valid reviewer result, by position only.
func checkFindingIDs(data []byte) error {
	var res struct {
		Findings []struct {
			ID      string `json:"id"`
			PriorID string `json:"priorId"`
		} `json:"findings"`
	}
	if err := json.Unmarshal(data, &res); err != nil {
		return errors.New("decode findings")
	}
	ids := make(map[string]bool, len(res.Findings))
	priors := make(map[string]bool, len(res.Findings))
	for i, f := range res.Findings {
		if ids[f.ID] {
			return fmt.Errorf("findings[%d]: duplicate id", i)
		}
		ids[f.ID] = true
		if f.PriorID == "" {
			continue
		}
		if priors[f.PriorID] {
			return fmt.Errorf("findings[%d]: duplicate priorId", i)
		}
		priors[f.PriorID] = true
	}
	return nil
}
