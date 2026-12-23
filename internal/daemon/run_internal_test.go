package daemon

import (
	"errors"
	"strings"
	"testing"

	"github.com/syllik/deep-dark-factory/internal/core/model"
)

func TestDecodeResult_ErrorHoldsNoResultText(t *testing.T) {
	const marker = "result-text-marker"
	var r plannerResult
	err := decodeResult(model.ResultKindPlanner, []byte(`{"schema":"ddf.planner.result/v1","verdict":"`+marker+`"}`), &r)
	if !errors.Is(err, model.ErrInvalidResult) {
		t.Fatalf("decodeResult = %v, want ErrInvalidResult", err)
	}
	if want := "decode planner result: invalid role result"; err.Error() != want || strings.Contains(err.Error(), marker) {
		t.Errorf("error = %q, want %q", err, want)
	}
}
