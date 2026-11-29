package e2e

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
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

// editRecord rewrites the forge-local JSON record at path through edit, as
// the operator editing the file would: fields edit does not touch keep
// their encoded values. The write replaces the file atomically.
func editRecord(t *testing.T, path string, edit func(map[string]any)) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
	edit(m)
	out, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	writeFileAtomic(t, path, out)
}

func writeFileAtomic(t *testing.T, path string, b []byte) {
	t.Helper()
	tmp := filepath.Join(filepath.Dir(path), ".e2e-tmp-"+filepath.Base(path))
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

// editChange edits changes/<id>.json.
func (e *env) editChange(t *testing.T, id string, edit func(map[string]any)) {
	t.Helper()
	editRecord(t, filepath.Join(e.forgeRoot(), "changes", id+".json"), edit)
}

// editForgeTask edits tasks/<n>.json.
func (e *env) editForgeTask(t *testing.T, n int, edit func(map[string]any)) {
	t.Helper()
	editRecord(t, filepath.Join(e.forgeRoot(), "tasks", formatInt(n)+".json"), edit)
}

// editCheckAttempt edits check attempt n of head, checks/<head>/<n>.json.
func (e *env) editCheckAttempt(t *testing.T, head string, n int, edit func(map[string]any)) {
	t.Helper()
	editRecord(t, filepath.Join(e.forgeRoot(), "checks", head, formatInt(n)+".json"), edit)
}

// writeAnswer writes the local operator's answer id with body to forge-local
// task n, answers/<n>/<id>.json; id matches [A-Za-z0-9._-]{1,64}.
func (e *env) writeAnswer(t *testing.T, n int, id, body string, at time.Time) {
	t.Helper()
	dir := filepath.Join(e.forgeRoot(), "answers", formatInt(n))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(struct {
		Schema string    `json:"schema"`
		Body   string    `json:"body"`
		Author string    `json:"author"`
		Time   time.Time `json:"time"`
	}{"ddf.forge-local.answer/v1", body, "local-operator", at})
	if err != nil {
		t.Fatal(err)
	}
	writeFileAtomic(t, filepath.Join(dir, id+".json"), b)
}
