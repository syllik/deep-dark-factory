package e2e

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

// forgeTask is the part of a forge-local task record (tasks/<n>.json,
// docs/adapters/forge-local.md#records) the tests read.
type forgeTask struct {
	Kind      string `json:"kind"`
	Title     string `json:"title"`
	State     string `json:"state"`
	Marker    string `json:"marker"`
	CreatedBy string `json:"createdBy"`
}

func formatInt(n int) string { return strconv.Itoa(n) }

// forgeRoot is forge-local's directory of the project.
func (e *env) forgeRoot() string {
	return filepath.Join(e.cfg.DataDir, "forge-local", projectID)
}

// forgeTaskFile reads tasks/<n>.json; found is false when it does not
// exist.
func (e *env) forgeTaskFile(t *testing.T, n int) (forgeTask, bool) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(e.forgeRoot(), "tasks", formatInt(n)+".json"))
	if errors.Is(err, fs.ErrNotExist) {
		return forgeTask{}, false
	}
	if err != nil {
		t.Fatal(err)
	}
	var r forgeTask
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatalf("decode task record %d: %v", n, err)
	}
	return r, true
}

// forgeTaskCount counts the task records of forge-local.
func (e *env) forgeTaskCount(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(e.forgeRoot(), "tasks"))
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, en := range entries {
		if en.Type().IsRegular() && filepath.Ext(en.Name()) == ".json" {
			n++
		}
	}
	return n
}
