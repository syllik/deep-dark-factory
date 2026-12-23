package patch_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/syllik/deep-dark-factory/internal/core/workspace/patch"
)

// testMemory is far below MaxGitMemory, so that no git of these tests can
// take much memory of the host.
const testMemory = 128 << 20

// applyLimited is applyFixture.apply with testMemory as the limit.
func (f applyFixture) applyLimited(t *testing.T, in patch.Input) (patch.Outcome, error) {
	t.Helper()
	scratch := f.scratch(t)
	before := f.state(t)
	got, err := patch.ApplyLimited(t.Context(), f.r, f.clone, scratch, in, testMemory)
	if _, statErr := os.Lstat(scratch); statErr == nil {
		t.Errorf("scratch %s exists after Apply", scratch)
	}
	wt := gitOut(t, f.r, f.clone, nil, "worktree", "list", "--porcelain")
	if n := strings.Count("\n"+wt, "\nworktree "); n != 1 {
		t.Errorf("%d worktrees registered:\n%s", n, wt)
	}
	if after := f.state(t); after != before {
		t.Errorf("clone state changed:\n%s\nwas:\n%s", after, before)
	}
	return got, err
}

func checkTooLarge(t *testing.T, got patch.Outcome, err error) {
	t.Helper()
	ref, ok := got.(patch.Refused)
	if err != nil || !ok || ref.Reason != patch.ReasonTooLarge || len(ref.Paths) != 0 {
		t.Errorf("Apply = %+v, %v; want Refused %s without paths", got, err, patch.ReasonTooLarge)
	}
}

// Each entry of these patches is tiny and makes git keep one more copy of
// big.txt.
func TestApply_MemoryLimitOnEntries(t *testing.T) {
	const line = "an ordinary line of text that is sixty-three characters long...\n"
	big := strings.Repeat(line, 4<<20/len(line))
	f := newApplyFixture(t)
	f.base = commitOn(t, f.r, f.src, f.base, map[string]string{"big.txt": big}, nil)
	f.clone = cleanClone(t, f.r, f.src)
	blob := gitOut(t, f.r, f.src, nil, "rev-parse", f.base+":big.txt")

	header := func(to string) string { return "diff --git a/big.txt b/" + to + "\n" }
	forthAndBack := func(i int, forth, back string) string {
		if i%2 == 0 {
			return forth
		}
		return back
	}
	hunk := func(from, to string) string {
		return header("big.txt") + "--- a/big.txt\n+++ b/big.txt\n@@ -1,4 +1,4 @@\n-" + from + "+" + to + strings.Repeat(" "+line, 3)
	}
	cases := []struct {
		name  string
		entry func(i int) string
		paths int // changed paths of an odd number of entries; 0: one per entry
	}{
		{"copy", func(i int) string {
			to := fmt.Sprintf("copy%d.txt", i)
			return header(to) + "similarity index 100%\ncopy from big.txt\ncopy to " + to + "\n"
		}, 0},
		{"rename", func(i int) string {
			to := fmt.Sprintf("renamed%d.txt", i)
			return header(to) + "similarity index 100%\nrename from big.txt\nrename to " + to + "\n"
		}, 0},
		{"mode", func(i int) string {
			return header("big.txt") + forthAndBack(i, "old mode 100644\nnew mode 100755\n", "old mode 100755\nnew mode 100644\n")
		}, 1},
		{"text hunk", func(i int) string {
			return forthAndBack(i, hunk(line, "changed\n"), hunk("changed\n", line))
		}, 1},
		{"binary with an existing blob", func(i int) string {
			name := fmt.Sprintf("new%d.bin", i)
			return "diff --git a/" + name + " b/" + name + "\nnew file mode 100644\nindex " + strings.Repeat("0", len(blob)) + ".." + blob +
				"\nGIT binary patch\nliteral 0\nHcmV?d00001\n\nliteral 0\nHcmV?d00001\n\n"
		}, 0},
	}
	for _, c := range cases {
		in := func(entries int) patch.Input {
			var p strings.Builder
			for i := range entries {
				p.WriteString(c.entry(i))
			}
			return patch.Input{Base: f.base, ChangedFrom: f.base, Patch: []byte(p.String())}
		}
		t.Run(c.name+"/3 entries", func(t *testing.T) {
			got, err := f.applyLimited(t, in(3))
			a, ok := got.(patch.Applied)
			want := c.paths
			if want == 0 {
				want = 3
			}
			if err != nil || !ok || len(a.ChangedPaths) != want {
				t.Errorf("Apply = %+v, %v; want Applied with %d changed paths", got, err, want)
			}
		})
		t.Run(c.name+"/61 entries", func(t *testing.T) {
			got, err := f.applyLimited(t, in(61))
			checkTooLarge(t, got, err)
		})
	}
}

// The file fits in the limit when git applies it; the line diff of the
// changed paths does not.
func TestApply_MemoryLimitOnChangedPaths(t *testing.T) {
	f := newApplyFixture(t)
	// Without a line diff of its own, the unlimited git of the test stays small.
	writeFile(t, filepath.Join(f.src, ".git", "info", "attributes"), "lines.txt -diff\n", 0o644)
	p := f.patchTo(t, map[string]string{"lines.txt": strings.Repeat("\n", 16<<20)}, nil)
	if !strings.Contains(string(p), "\nliteral 16777216\n") || len(p) >= 1<<20 {
		t.Fatalf("patch of %d bytes, want a small one with a literal of 16 MiB", len(p))
	}
	got, err := f.applyLimited(t, patch.Input{Base: f.base, ChangedFrom: f.base, Patch: p})
	checkTooLarge(t, got, err)
}
