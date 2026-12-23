package patch

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/binary"
	"errors"
	"math/rand/v2"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// zlibOf compresses b.
func zlibOf(t *testing.T, b []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zlib.NewWriter(&buf)
	if _, err := w.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// lines85 writes raw as git's base-85 lines, without the closing empty line.
func lines85(raw []byte) string {
	const digits = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz!#$%&()*+-;<=>?@^_`{|}~"
	var sb strings.Builder
	for len(raw) > 0 {
		line := raw[:min(52, len(raw))]
		raw = raw[len(line):]
		if len(line) <= 26 {
			sb.WriteByte(byte('A' + len(line) - 1))
		} else {
			sb.WriteByte(byte('a' + len(line) - 27))
		}
		for len(line) > 0 {
			var group [4]byte
			line = line[copy(group[:], line):]
			v := binary.BigEndian.Uint32(group[:])
			var out [5]byte
			for i := 4; i >= 0; i-- {
				out[i] = digits[v%85]
				v /= 85
			}
			sb.Write(out[:])
		}
		sb.WriteByte('\n')
	}
	return sb.String()
}

// deltaData is the inflated data of a delta: source size 1, the result size
// and rest.
func deltaData(result uint64, rest ...byte) []byte {
	return append(binary.AppendUvarint([]byte{1}, result), rest...)
}

// deltaHunk is a complete delta hunk over data that declares size n.
func deltaHunk(t *testing.T, n int, data []byte) string {
	t.Helper()
	return "delta " + strconv.Itoa(n) + "\n" + lines85(zlibOf(t, data)) + "\n"
}

func literalHeader(n int) string { return "literal " + strconv.Itoa(n) + "\n" }

func TestBinaryRefusal(t *testing.T) {
	const file = "diff --git a/f b/f\nindex " + oidA + ".." + oidB + " 100644\nGIT binary patch\n"
	const body = "HcmV?d00001\n\n"
	delta := func(result uint64) string {
		d := deltaData(result, 0x90, 1)
		return deltaHunk(t, len(d), d)
	}
	// Incompressible, so the data takes several base-85 lines.
	long := deltaData(MaxBinaryBytes-1000, make([]byte, 1000-5)...)
	rnd := rand.New(rand.NewPCG(1, 2))
	for i := 5; i < len(long); i++ {
		long[i] = byte(rnd.Uint32())
	}
	if len(long) != 1000 {
		t.Fatalf("long delta has %d bytes, want 1000", len(long))
	}
	small := deltaData(5, 0x90, 5)
	raw := lines85(zlibOf(t, small))
	smallHeader := "delta " + strconv.Itoa(len(small)) + "\n"

	cases := []struct {
		name, patch string
		want        Reason
	}{
		{"no binary hunk", "diff --git a/f b/f\n--- a/f\n+++ b/f\n@@ -1 +1 @@\n-a\n+b\n", ""},
		{"empty literal", file + "literal 0\n" + body, ""},
		{"literal at the bound", file + literalHeader(MaxBinaryBytes) + body, ""},
		{"sum at the bound", file + literalHeader(MaxBinaryBytes-7) + body + literalHeader(7) + body, ""},
		{"small delta", file + smallHeader + raw + "\n", ""},
		{"delta and its result at the bound", file + deltaHunk(t, len(long), long), ""},
		{"headers inside text lines", "@@ -1,2 +1,2 @@\n+literal 99999999999999999999\n-delta 99999999999999999999\n literal 99999999999999999999\n", ""},

		{"literal above the bound", file + literalHeader(MaxBinaryBytes+1) + body, ReasonTooLarge},
		{"last line without a newline", file + "literal " + strconv.Itoa(MaxBinaryBytes+1), ReasonTooLarge},
		{"forward and reverse above the bound", file + literalHeader(MaxBinaryBytes) + body + literalHeader(1) + body, ReasonTooLarge},
		{"two files above the bound", file + literalHeader(MaxBinaryBytes) + body + file + literalHeader(1) + body, ReasonTooLarge},
		{"delta above the bound", file + deltaHunk(t, MaxBinaryBytes+1, small), ReasonTooLarge},
		{"delta result above the bound", file + delta(1<<40), ReasonTooLarge},
		{"delta result one above the bound", file + literalHeader(1) + body + deltaHunk(t, len(long), long), ReasonTooLarge},
		{"delta results above the bound in sum", file + delta(MaxBinaryBytes/2) + delta(MaxBinaryBytes/2), ReasonTooLarge},
		{"largest delta result", file + delta(1<<64-1), ReasonTooLarge},
		{"largest uint64", file + literalHeader(1) + body + "literal 18446744073709551615\n" + body, ReasonTooLarge},
		{"number above uint64", file + "literal 18446744073709551616\n" + body, ReasonTooLarge},
		{"30 digits", file + "literal " + strings.Repeat("9", 30) + "\n" + body, ReasonTooLarge},
		{"first refusal wins, size", file + literalHeader(MaxBinaryBytes+1) + body + "literal x\n", ReasonTooLarge},

		{"first refusal wins, form", file + "literal x\n" + body + literalHeader(MaxBinaryBytes+1), ReasonDoesNotApply},
		{"no number", file + "literal \n" + body, ReasonDoesNotApply},
		{"minus", file + "literal -1\n" + body, ReasonDoesNotApply},
		{"plus", file + "literal +1\n" + body, ReasonDoesNotApply},
		{"two spaces", file + "literal  5\n" + body, ReasonDoesNotApply},
		{"leading zero", file + "literal 05\n" + body, ReasonDoesNotApply},
		{"trailing text", file + "literal 5 x\n" + body, ReasonDoesNotApply},
		{"carriage return", file + "literal 5\r\n" + body, ReasonDoesNotApply},
		{"tab", file + "literal \t5\n" + body, ReasonDoesNotApply},
		{"delta without a number", file + "delta x\n" + raw + "\n", ReasonDoesNotApply},
		{"delta without data", file + smallHeader + "\n", ReasonDoesNotApply},
		{"delta at the end of the patch", file + strings.TrimSuffix(smallHeader, "\n"), ReasonDoesNotApply},
		{"delta without the empty line", file + smallHeader + raw, ReasonDoesNotApply},
		{"bad length character", file + smallHeader + "0" + raw[1:] + "\n", ReasonDoesNotApply},
		{"length below the groups", file + smallHeader + "A" + raw[1:] + "\n", ReasonDoesNotApply},
		{"length above the groups", file + smallHeader + "z" + raw[1:] + "\n", ReasonDoesNotApply},
		{"bad character", file + smallHeader + raw[:1] + "\"" + raw[2:] + "\n", ReasonDoesNotApply},
		{"length character alone", file + smallHeader + "A\n" + raw + "\n", ReasonDoesNotApply},
		{"wrong line length", file + smallHeader + strings.TrimSuffix(raw, "\n") + "0\n\n", ReasonDoesNotApply},
		// "|NsC0" is 0xffffffff.
		{"group above 32 bits", file + smallHeader + raw + "D|NsC1\n\n", ReasonDoesNotApply},
		{"not zlib", file + smallHeader + lines85([]byte("not zlib")) + "\n", ReasonDoesNotApply},
		{"zlib header cut", file + smallHeader + lines85([]byte{0x78}) + "\n", ReasonDoesNotApply},
		{"stream cut inside the numbers", file + "delta 9\n" + lines85(zlibOf(t, []byte{1, 0x80})) + "\n", ReasonDoesNotApply},
		{"size below the numbers", file + deltaHunk(t, 1, small), ReasonDoesNotApply},
		{"delta of size 0", file + deltaHunk(t, 0, small), ReasonDoesNotApply},
		{"result above 64 bits", file + deltaHunk(t, 12, append([]byte{1}, append(bytes.Repeat([]byte{0xff}, 10), 1)...)), ReasonDoesNotApply},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got, err := binaryRefusal(t.Context(), []byte(c.patch)); got != c.want || err != nil {
				t.Errorf("binaryRefusal = %q, %v; want %q", got, err, c.want)
			}
		})
	}
}

// The largest group is valid; the test above refuses the next one.
func TestDecodeBinaryLines(t *testing.T) {
	got, ok := decodeBinaryLines(nil, []byte("D|NsC0\nA0RR91\n\nrest"))
	if want := []byte{0xff, 0xff, 0xff, 0xff, 1}; !ok || !bytes.Equal(got, want) {
		t.Errorf("decodeBinaryLines = %x, %v; want %x", got, ok, want)
	}
}

func TestBinaryRefusal_ReusesReaders(t *testing.T) {
	small := deltaData(5, 0x90, 5)
	p := []byte(strings.Repeat(deltaHunk(t, len(small), small), 10000))
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	reason, err := binaryRefusal(t.Context(), p)
	runtime.ReadMemStats(&after)
	if reason != "" || err != nil {
		t.Errorf("binaryRefusal = %q, %v; want no refusal", reason, err)
	}
	if n := after.TotalAlloc - before.TotalAlloc; n >= 16<<20 {
		t.Errorf("binaryRefusal allocated %d bytes, want less than 16 MiB", n)
	}
}

// countingContext is cancelled from call number left+1 of Err on.
type countingContext struct {
	context.Context
	left int
}

func (c *countingContext) Err() error {
	if c.left--; c.left < 0 {
		return context.Canceled
	}
	return nil
}

func TestBinaryRefusal_Cancelled(t *testing.T) {
	small := deltaData(5, 0x90, 5)
	p := strings.Repeat(deltaHunk(t, len(small), small), 5) + "delta x\n"
	reason, err := binaryRefusal(&countingContext{Context: t.Context(), left: 3}, []byte(p))
	if reason != "" || !errors.Is(err, context.Canceled) {
		t.Errorf("binaryRefusal = %q, %v; want context.Canceled", reason, err)
	}

	in := Input{Base: oidA, ChangedFrom: oidA, Patch: []byte(p)}
	dir := t.TempDir()
	out, err := Apply(&countingContext{Context: t.Context(), left: 3}, nil, dir, filepath.Join(dir, "scratch"), in)
	if out != nil || !errors.Is(err, context.Canceled) || !strings.HasPrefix(err.Error(), "apply: ") {
		t.Errorf("Apply = %v, %v; want no outcome and a wrapped context.Canceled", out, err)
	}
}
