package model_test

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/schemas"
)

func newValidator(t *testing.T) *model.ResultValidator {
	t.Helper()
	v, err := model.NewResultValidator()
	if err != nil {
		t.Fatalf("NewResultValidator: %v", err)
	}
	return v
}

func TestValidate_AcceptsExamples(t *testing.T) {
	v := newValidator(t)
	paths, err := filepath.Glob(filepath.Join("..", "..", "..", "schemas", "examples", "*.result.json"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("glob examples: %v, %d files", err, len(paths))
	}
	for _, p := range paths {
		name := filepath.Base(p)
		t.Run(name, func(t *testing.T) {
			kind, err := model.ParseResultKind(strings.SplitN(strings.TrimSuffix(name, ".result.json"), "-", 2)[0])
			if err != nil {
				t.Fatalf("kind of %s: %v", name, err)
			}
			data, err := os.ReadFile(p)
			if err != nil {
				t.Fatalf("read %s: %v", p, err)
			}
			if err := v.Validate(kind, data); err != nil {
				t.Errorf("Validate(%s, %s) = %v", kind, name, err)
			}
		})
	}
}

func TestValidate_RejectsInvalidResults(t *testing.T) {
	const validPlanner = `{"schema":"ddf.planner.result/v1","verdict":"READY","spec":"s","acceptance":["a"],"riskProposal":"low"}`
	const validReviewer = `{"schema":"ddf.reviewer.result/v1","role":"r1","verdict":"APPROVE","findings":[` +
		`{"id":"r1-1","priorId":"r1-3","severity":"P3","category":"docs","evidence":"e"},` +
		`{"id":"r1-2","priorId":"r1-4","severity":"P2","category":"correctness","evidence":"e"}]}`
	const validExecutor = `{"schema":"ddf.executor.result/v1","verdict":"COMPLETE","summary":"s","verify":{"commands":["go test ./..."],"passed":true}}`
	v := newValidator(t)
	for _, tt := range []struct {
		name string
		kind model.ResultKind
		data string
	}{
		{"planner READY without acceptance", model.ResultKindPlanner, `{"schema":"ddf.planner.result/v1","verdict":"READY","spec":"s","riskProposal":"low"}`},
		{"executor COMPLETE with verify failed", model.ResultKindExecutor, strings.Replace(validExecutor, `"passed":true`, `"passed":false`, 1)},
		{"reviewer APPROVE with P1 finding (spec §6.3)", model.ResultKindReviewer, `{"schema":"ddf.reviewer.result/v1","role":"r1","verdict":"APPROVE","findings":[{"id":"r1-1","severity":"P1","category":"correctness","evidence":"e"}]}`},
		{"trailing data", model.ResultKindExecutor, validExecutor + ` {}`},
		{"planner result as executor", model.ResultKindExecutor, validPlanner},
		{"not JSON", model.ResultKindPlanner, `{`},
		{"reviewer finding with empty priorId", model.ResultKindReviewer, `{"schema":"ddf.reviewer.result/v1","role":"r1","verdict":"APPROVE","findings":[{"id":"r1-1","priorId":"","severity":"P3","category":"docs","evidence":"e"}]}`},
		{"reviewer duplicate finding id", model.ResultKindReviewer, strings.Replace(validReviewer, `"id":"r1-2"`, `"id":"r1-1"`, 1)},
		{"reviewer duplicate priorId", model.ResultKindReviewer, strings.Replace(validReviewer, `"priorId":"r1-4"`, `"priorId":"r1-3"`, 1)},
		{"duplicate member with equal values", model.ResultKindPlanner, strings.Replace(validPlanner, `"verdict":"READY"`, `"verdict":"READY","verdict":"READY"`, 1)},
		{"duplicate member in verify", model.ResultKindExecutor, strings.Replace(validExecutor, `"passed":true`, `"passed":false,"passed":true`, 1)},
		{"duplicate member in a wontFix item", model.ResultKindExecutor, strings.Replace(validExecutor, `"summary":"s"`,
			`"summary":"s","wontFix":[{"findingId":"a","reason":"x","reason":"y"}]`, 1)},
		{"duplicate member with an escaped name", model.ResultKindExecutor, strings.Replace(validExecutor, `"verdict":"COMPLETE"`,
			`"verdict":"COMPLETE","\u0076erdict":"COMPLETE"`, 1)},
		{"duplicate member in a replaced value", model.ResultKindExecutor, strings.Replace(validExecutor, `"verify":`,
			`"verify":{"commands":[],"passed":true,"passed":true},"verify":`, 1)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if err := v.Validate(tt.kind, []byte(tt.data)); !errors.Is(err, model.ErrInvalidResult) {
				t.Errorf("Validate = %v, want ErrInvalidResult", err)
			}
		})
	}
	// Controls: the bases of the cases above are valid.
	if err := v.Validate(model.ResultKindReviewer, []byte(validReviewer)); err != nil {
		t.Errorf("valid reviewer: %v", err)
	}
	if err := v.Validate(model.ResultKindPlanner, []byte(validPlanner)); err != nil {
		t.Errorf("valid planner: %v", err)
	}
	if err := v.Validate(model.ResultKindExecutor, []byte(validExecutor)); err != nil {
		t.Errorf("valid executor: %v", err)
	}
	badUTF8 := strings.Replace(validExecutor, `"summary":"s"`, "\"summary\":\"s\xff\"", 1)
	if err := v.Validate(model.ResultKindExecutor, []byte(badUTF8)); err != nil {
		t.Errorf("valid executor with an invalid UTF-8 byte: %v", err)
	}
}

// TestValidate_ErrorHoldsNoResultText places a marker in every kind of
// failure: the whole error text is fixed or built from the schema.
func TestValidate_ErrorHoldsNoResultText(t *testing.T) {
	const marker = "result-text-marker"
	const planner = `{"schema":"ddf.planner.result/v1","verdict":"ASK","question":"q"`
	reviewer := func(findings string) string {
		return `{"schema":"ddf.reviewer.result/v1","role":"r1","verdict":"APPROVE","findings":[` + findings + `]}`
	}
	finding := func(ids string) string {
		return `{` + ids + `,"severity":"P3","category":"docs","evidence":"e"}`
	}
	v := newValidator(t)
	for _, tt := range []struct {
		name string
		kind model.ResultKind
		data string
		want string
	}{
		{"property name", model.ResultKindPlanner, planner + `,"` + marker + `":1}`,
			"validate planner result: invalid role result: schema rule #/additionalProperties"},
		{"property name of a referenced schema", model.ResultKindReviewer, reviewer(finding(`"id":"a","` + marker + `":1`)),
			"validate reviewer result: invalid role result: schema rule #/$defs/finding/additionalProperties"},
		{"enum value", model.ResultKindPlanner, strings.Replace(planner, "ASK", marker, 1) + `}`,
			"validate planner result: invalid role result: schema rule #/properties/verdict/enum"},
		{"const value", model.ResultKindPlanner, strings.Replace(planner, "ddf.planner.result/v1", marker, 1) + `}`,
			"validate planner result: invalid role result: schema rule #/properties/schema/const"},
		{"duplicate id", model.ResultKindReviewer, reviewer(finding(`"id":"`+marker+`"`) + "," + finding(`"id":"`+marker+`"`)),
			"validate reviewer result: invalid role result: findings[1]: duplicate id"},
		{"duplicate priorId", model.ResultKindReviewer,
			reviewer(finding(`"id":"a","priorId":"`+marker+`"`) + "," + finding(`"id":"b","priorId":"`+marker+`"`)),
			"validate reviewer result: invalid role result: findings[1]: duplicate priorId"},
		{"duplicate member in a finding", model.ResultKindReviewer, reviewer(finding(`"id":{"` + marker + `":1},"id":"a"`)),
			"parse reviewer result: invalid role result: duplicate member"},
		{"duplicated name", model.ResultKindPlanner, planner + `,"` + marker + `":1,"` + marker + `":1}`,
			"parse planner result: invalid role result: duplicate member"},
		{"first value of a duplicate member", model.ResultKindPlanner, strings.Replace(planner, `"verdict":`, `"verdict":"`+marker+`","verdict":`, 1) + `}`,
			"parse planner result: invalid role result: duplicate member"},
		{"broken JSON", model.ResultKindExecutor, `{"` + marker + `":` + marker,
			"parse executor result: invalid role result: not exactly one JSON value"},
		{"trailing data", model.ResultKindPlanner, planner + `} "` + marker + `"`,
			"parse planner result: invalid role result: not exactly one JSON value"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := v.Validate(tt.kind, []byte(tt.data))
			if !errors.Is(err, model.ErrInvalidResult) {
				t.Fatalf("Validate = %v, want ErrInvalidResult", err)
			}
			if strings.Contains(err.Error(), marker) {
				t.Errorf("error quotes the result: %v", err)
			}
			if err.Error() != tt.want {
				t.Errorf("error = %q, want %q", err, tt.want)
			}
		})
	}
}

func TestValidate_SchemaLocationsSortedAndCapped(t *testing.T) {
	const data = `{"schema":"x","role":"x","verdict":"x","raiseRisk":"x","extra":1,"findings":[` +
		`{"id":"","severity":"x","category":"x","evidence":""},{"id":"","severity":"x","category":"x","evidence":""}],` +
		`"hardStopChecklist":[{"item":"","status":"x"}]}`
	const want = "validate reviewer result: invalid role result: schema rule #/$defs/finding/properties/category/enum, " +
		"#/$defs/finding/properties/evidence/minLength, #/$defs/finding/properties/id/minLength, " +
		"#/$defs/finding/properties/severity/enum, #/additionalProperties and 6 more"
	v := newValidator(t)
	for i := range 20 {
		err := v.Validate(model.ResultKindReviewer, []byte(data))
		if !errors.Is(err, model.ErrInvalidResult) {
			t.Fatalf("Validate = %v, want ErrInvalidResult", err)
		}
		if err.Error() != want {
			t.Fatalf("call %d: error = %q, want %q", i+1, err, want)
		}
	}
}

// TestReviewerFindingSchema_MatchesModel fails when the reviewer schema has a
// finding property that model.Finding does not carry.
func TestReviewerFindingSchema_MatchesModel(t *testing.T) {
	raw, err := fs.ReadFile(schemas.FS(), "reviewer.result.json")
	if err != nil {
		t.Fatalf("read schema: %v", err)
	}
	var doc struct {
		Defs struct {
			Finding struct {
				Properties map[string]json.RawMessage `json:"properties"`
			} `json:"finding"`
		} `json:"$defs"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parse schema: %v", err)
	}
	if len(doc.Defs.Finding.Properties) == 0 {
		t.Fatal("schema has no $defs.finding.properties")
	}
	tags := map[string]bool{}
	ft := reflect.TypeFor[model.Finding]()
	for i := range ft.NumField() {
		name, _, _ := strings.Cut(ft.Field(i).Tag.Get("json"), ",")
		tags[name] = true
	}
	for prop := range doc.Defs.Finding.Properties {
		if !tags[prop] {
			t.Errorf("schema finding property %q has no model.Finding field", prop)
		}
	}
}

func TestValidate_UnknownKind(t *testing.T) {
	v := newValidator(t)
	if err := v.Validate(model.ResultKind("other"), []byte(`{}`)); err == nil {
		t.Error("Validate with unknown kind: want error")
	}
}

func TestResultSchemaID_MatchesEmbeddedSchemas(t *testing.T) {
	kinds := []model.ResultKind{model.ResultKindPlanner, model.ResultKindExecutor, model.ResultKindReviewer}
	byID := map[model.SchemaID]model.ResultKind{}
	for _, k := range kinds {
		id, err := model.ResultSchemaID(k)
		if err != nil {
			t.Fatalf("ResultSchemaID(%s): %v", k, err)
		}
		if prev, dup := byID[id]; dup {
			t.Fatalf("schema id %s maps to %s and %s", id, prev, k)
		}
		byID[id] = k
	}
	names, err := fs.Glob(schemas.FS(), "*.result.json")
	if err != nil {
		t.Fatalf("glob: %v", err)
	}
	seen := map[model.ResultKind]string{}
	for _, name := range names {
		raw, err := fs.ReadFile(schemas.FS(), name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		var doc struct {
			ID model.SchemaID `json:"$id"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		k, ok := byID[doc.ID]
		if !ok {
			t.Errorf("%s: $id %q is no role-result schema id", name, doc.ID)
			continue
		}
		if prev, dup := seen[k]; dup {
			t.Errorf("kind %s has two files: %s and %s", k, prev, name)
		}
		seen[k] = name
	}
	for _, k := range kinds {
		if _, ok := seen[k]; !ok {
			t.Errorf("kind %s has no embedded schema file", k)
		}
	}
}
