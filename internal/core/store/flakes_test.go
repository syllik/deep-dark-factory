package store_test

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/syllik/deep-dark-factory/internal/core/store"
)

func utcFlakes(fs ...store.Flake) []store.Flake {
	for i := range fs {
		fs[i].SeenAt = fs[i].SeenAt.UTC()
	}
	return fs
}

func TestFlakes_RecordList(t *testing.T) {
	s, _ := newTestStore(t)
	task, other := newTask(t, "1"), newTask(t, "2")
	mustCreate(t, s, task)
	mustCreate(t, s, other)
	b := store.Flake{TestID: "verify", Key: task.Key, ChangeID: "c1", HeadSHA: "h1", SeenAt: t0}
	a := store.Flake{TestID: "lint", Key: task.Key, ChangeID: "c1", HeadSHA: "h1", SeenAt: t0}
	o := store.Flake{TestID: "verify", Key: other.Key, ChangeID: "c9", HeadSHA: "h9", SeenAt: t0}
	for _, f := range []store.Flake{b, a, o} {
		if err := s.RecordFlake(t.Context(), f); err != nil {
			t.Fatalf("RecordFlake %s: %v", f.TestID, err)
		}
	}
	got, err := s.ListFlakes(t.Context(), task.Key)
	if err != nil || !reflect.DeepEqual(got, utcFlakes(a, b)) {
		t.Fatalf("ListFlakes = %+v, %v; want %+v", got, err, utcFlakes(a, b))
	}

	// upsert: the same test, task and change keeps one row with the new head and time
	b2 := store.Flake{TestID: "verify", Key: task.Key, ChangeID: "c1", HeadSHA: "h2", SeenAt: t0.Add(time.Minute)}
	if err := s.RecordFlake(t.Context(), b2); err != nil {
		t.Fatalf("RecordFlake upsert: %v", err)
	}
	got, err = s.ListFlakes(t.Context(), task.Key)
	if err != nil || !reflect.DeepEqual(got, utcFlakes(a, b2)) {
		t.Fatalf("ListFlakes after upsert = %+v, %v", got, err)
	}
	if got, err := s.ListFlakes(t.Context(), other.Key); err != nil || !reflect.DeepEqual(got, utcFlakes(o)) {
		t.Fatalf("ListFlakes other = %+v, %v", got, err)
	}
	if got, err := s.ListFlakes(t.Context(), newTask(t, "404").Key); err != nil || len(got) != 0 {
		t.Fatalf("ListFlakes unknown task = %+v, %v", got, err)
	}
}

func TestFlakes_Refused(t *testing.T) {
	s, _ := newTestStore(t)
	task := newTask(t, "1")
	mustCreate(t, s, task)
	good := store.Flake{TestID: "verify", Key: task.Key, ChangeID: "c1", HeadSHA: "h1", SeenAt: t0}
	missing := good
	missing.Key = newTask(t, "404").Key
	if err := s.RecordFlake(t.Context(), missing); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("RecordFlake unknown task = %v, want ErrNotFound", err)
	}
	for name, mut := range map[string]func(*store.Flake){
		"bad key":      func(f *store.Flake) { f.Key = "bad" },
		"empty test":   func(f *store.Flake) { f.TestID = "" },
		"empty change": func(f *store.Flake) { f.ChangeID = "" },
		"empty head":   func(f *store.Flake) { f.HeadSHA = "" },
		"zero seen":    func(f *store.Flake) { f.SeenAt = time.Time{} },
	} {
		f := good
		mut(&f)
		if err := s.RecordFlake(t.Context(), f); err == nil {
			t.Errorf("RecordFlake %s succeeded", name)
		}
	}
	if got, err := s.ListFlakes(t.Context(), task.Key); err != nil || len(got) != 0 {
		t.Fatalf("ListFlakes after refused writes = %+v, %v", got, err)
	}
}
