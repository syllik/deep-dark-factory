package patch

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"context"
	"encoding/binary"
	"io"
	"math"
	"strconv"
)

// binaryRefusal returns why p's binary hunks keep it from git, or "". git
// allocates every size a hunk declares before it checks the data, so
// MaxBinaryBytes must hold before git sees the patch.
//
// Every line that starts like a hunk header counts, a superset of the hunks
// git reads: no other line git diff writes starts like that. A cancelled ctx is
// an error, checked at each of these lines.
func binaryRefusal(ctx context.Context, p []byte) (Reason, error) {
	var deltas deltaScanner
	var total uint64
	fits := func(n uint64) bool {
		if n > MaxBinaryBytes-total {
			return false
		}
		total += n
		return true
	}
	for len(p) > 0 {
		var line []byte
		line, p, _ = bytes.Cut(p, []byte{'\n'})
		size, isDelta := bytes.CutPrefix(line, []byte("delta "))
		if !isDelta {
			var isLiteral bool
			if size, isLiteral = bytes.CutPrefix(line, []byte("literal ")); !isLiteral {
				continue
			}
		}
		if err := ctx.Err(); err != nil {
			return "", err
		}
		n, reason := hunkSize(size)
		if reason != "" {
			return reason, nil
		}
		if !fits(n) {
			return ReasonTooLarge, nil
		}
		if !isDelta {
			continue
		}
		result, ok := deltas.resultSize(p, n)
		if !ok {
			return ReasonDoesNotApply, nil
		}
		if !fits(result) {
			return ReasonTooLarge, nil
		}
	}
	return "", nil
}

// hunkSize reads the number of a hunk header. Only the form git diff writes
// is accepted, because git's strtoul also takes signs, white space and
// trailing text.
func hunkSize(s []byte) (uint64, Reason) {
	if len(s) == 0 || (s[0] == '0' && len(s) > 1) {
		return 0, ReasonDoesNotApply
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0, ReasonDoesNotApply
		}
	}
	n, err := strconv.ParseUint(string(s), 10, 64)
	if err != nil {
		return 0, ReasonTooLarge // only digits, so the number is out of range
	}
	return n, ""
}

// deltaScanner reads the result sizes of delta hunks. It reuses its buffers and
// readers, so many tiny deltas cost no memory each. It is not used again after
// a failed resultSize.
type deltaScanner struct {
	data    []byte // decoded base-85 lines
	src     bytes.Reader
	inflate io.ReadCloser // nil before the first delta; also a zlib.Resetter
	limit   io.LimitedReader
	buf     *bufio.Reader
}

// resultSize returns the size of the result of the delta hunk whose data
// starts p and inflates to n bytes. The size is in no header: it is the
// second number of the inflated data, after the source size.
func (d *deltaScanner) resultSize(p []byte, n uint64) (uint64, bool) {
	var ok bool
	if d.data, ok = decodeBinaryLines(d.data[:0], p); !ok {
		return 0, false
	}
	d.src.Reset(d.data)
	if zr, ok := d.inflate.(zlib.Resetter); ok {
		if err := zr.Reset(&d.src, nil); err != nil {
			return 0, false
		}
	} else {
		var err error
		if d.inflate, err = zlib.NewReader(&d.src); err != nil {
			return 0, false
		}
		d.buf = bufio.NewReader(nil)
	}
	// n is at most MaxBinaryBytes here.
	d.limit = io.LimitedReader{R: d.inflate, N: int64(n)}
	d.buf.Reset(&d.limit)
	if _, err := binary.ReadUvarint(d.buf); err != nil {
		return 0, false
	}
	result, err := binary.ReadUvarint(d.buf)
	return result, err == nil
}

// base85 is git's alphabet, which differs from encoding/ascii85.
var base85 = []byte("0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz!#$%&()*+-;<=>?@^_`{|}~")

// decodeBinaryLines appends to out the base-85 lines at the start of p, decoded,
// up to the empty line that ends a hunk. A line is one length character and groups of 5
// characters for 4 bytes.
func decodeBinaryLines(out, p []byte) ([]byte, bool) {
	for {
		line, rest, found := bytes.Cut(p, []byte{'\n'})
		if !found {
			return nil, false
		}
		if len(line) == 0 {
			return out, true
		}
		p = rest
		var size int
		switch c := line[0]; {
		case 'A' <= c && c <= 'Z':
			size = int(c-'A') + 1
		case 'a' <= c && c <= 'z':
			size = int(c-'a') + 27
		default:
			return nil, false
		}
		chars := line[1:]
		if len(chars)%5 != 0 || (size+3)/4 != len(chars)/5 {
			return nil, false
		}
		start := len(out)
		for ; len(chars) > 0; chars = chars[5:] {
			var v uint64
			for _, c := range chars[:5] {
				digit := bytes.IndexByte(base85, c)
				if digit < 0 {
					return nil, false
				}
				v = v*85 + uint64(digit)
			}
			if v > math.MaxUint32 {
				return nil, false
			}
			out = binary.BigEndian.AppendUint32(out, uint32(v))
		}
		out = out[:start+size]
	}
}
