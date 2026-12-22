package routing_test

import (
	"errors"
	"testing"

	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/policy"
	"github.com/syllik/deep-dark-factory/internal/core/routing"
)

func profile() policy.Profile {
	return policy.Profile{
		Autonomy:      policy.AutonomyPropose,
		LowMaxLines:   policy.DefaultLowMaxLines,
		Sensitive:     []string{"secrets/**"},
		CIEntrypoints: []string{"package.json"},
		Forbidden:     []string{"ops/**"},
	}
}

func TestPlannerDeep(t *testing.T) {
	tests := []struct {
		name  string
		texts []string
		want  bool
	}{
		{"risk.sensitive path", []string{"change secrets/key.go now"}, true},
		{"ciEntrypoints path", []string{"bump package.json please"}, true},
		{"project forbidden path", []string{"edit ops/run.sh"}, true},
		{"default forbidden path", []string{"edit .github/workflows/ci.yml"}, true},
		{"default hard-stop path", []string{"edit infra/main.tf"}, true},
		{"directory with a slash", []string{"everything in infra/ moves"}, true},
		{"glob in the text", []string{"touch deploy/** only"}, true},
		{"in backticks", []string{"edit `infra/main.go`"}, true},
		{"in a Markdown link target", []string{"see [the file](infra/main.go)"}, true},
		{"with a line number", []string{"bug at infra/main.go:12"}, true},
		{"at the end of a sentence", []string{"Fix infra/main.go."}, true},
		{"with a leading ./", []string{"run ./infra/main.go"}, true},
		{"different letter case", []string{"edit Infra/Main.go"}, true},
		{"bare Dockerfile", []string{"update the Dockerfile"}, true},
		{"in the second text", []string{"a title", "body names infra/main.go"}, true},
		{"no text", nil, false},
		{"empty text", []string{""}, false},
		{"no path", []string{"Make the list faster, please."}, false},
		{"only ordinary paths", []string{"edit internal/a.go and docs/b.md"}, false},
		{"bare deploy and infra as ordinary words", []string{"deploy the infra. Then deploy again"}, false},
		{"path with a .. segment", []string{"see ../infra/x"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := routing.PlannerDeep(profile(), tt.texts...)
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestPlannerDeep_InvalidProfile(t *testing.T) {
	bad := profile()
	bad.Forbidden = []string{"["}
	tests := []struct {
		name  string
		texts []string
	}{
		{"with text", []string{"edit infra/main.go"}},
		{"without text", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := routing.PlannerDeep(bad, tt.texts...)
			if !errors.Is(err, routing.ErrInvalidInput) || !errors.Is(err, policy.ErrInvalidProfile) {
				t.Fatalf("err = %v, want ErrInvalidInput and ErrInvalidProfile", err)
			}
			if got {
				t.Fatal("got true with an error")
			}
		})
	}
}

func TestPlannerRerun(t *testing.T) {
	ready, sensitive := model.PlannerVerdictReady, model.RiskClassSensitive
	tests := []struct {
		name     string
		deep     bool
		verdict  model.PlannerVerdict
		proposal model.RiskClass
		want     bool
		wantErr  bool
	}{
		{"below deep, READY and sensitive", false, ready, sensitive, true, false},
		{"at deep, READY and sensitive", true, ready, sensitive, false, false},
		{"below deep, READY and docs", false, ready, model.RiskClassDocs, false, false},
		{"below deep, READY and low", false, ready, model.RiskClassLow, false, false},
		{"below deep, READY and standard", false, ready, model.RiskClassStandard, false, false},
		{"below deep, DECOMPOSE ignores the proposal", false, model.PlannerVerdictDecompose, sensitive, false, false},
		{"below deep, ASK ignores the proposal", false, model.PlannerVerdictAsk, sensitive, false, false},
		{"below deep, REJECT ignores the proposal", false, model.PlannerVerdictReject, sensitive, false, false},
		{"refused: unknown verdict", false, "MAYBE", sensitive, false, true},
		{"refused: empty verdict", false, "", sensitive, false, true},
		{"refused: READY with an empty proposal", false, ready, "", false, true},
		{"refused: READY with an unknown proposal", false, ready, "extreme", false, true},
		{"refused: READY with a revert proposal", false, ready, model.RiskClassRevert, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := routing.PlannerRerun(tt.deep, tt.verdict, tt.proposal)
			if tt.wantErr != errors.Is(err, routing.ErrInvalidInput) || (!tt.wantErr && err != nil) {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
		})
	}
}
