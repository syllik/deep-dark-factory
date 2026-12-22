package ids_test

import (
	"regexp"
	"sync"
	"testing"

	"github.com/syllik/deep-dark-factory/internal/adapters/system/ids"
)

func TestNewID(t *testing.T) {
	const workers, perWorker = 8, 1250 // 10000 IDs
	var src ids.Source
	got := make([][]string, workers)
	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			for range perWorker {
				got[w] = append(got[w], src.NewID())
			}
		})
	}
	wg.Wait()

	form := regexp.MustCompile(`^[0-9a-f]{32}$`)
	seen := make(map[string]bool, workers*perWorker)
	for _, list := range got {
		for _, id := range list {
			if !form.MatchString(id) {
				t.Fatalf("NewID = %q, want 32 lower-case hex characters", id)
			}
			if seen[id] {
				t.Fatalf("NewID returned %q twice", id)
			}
			seen[id] = true
		}
	}
	if len(seen) != workers*perWorker {
		t.Errorf("got %d IDs, want %d", len(seen), workers*perWorker)
	}
}
