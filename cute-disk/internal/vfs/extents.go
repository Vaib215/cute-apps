package vfs

import (
	"encoding/binary"
	"os"
	"sort"
)

// span is a half-open byte range [off, end) within a block.
type span struct{ off, end int64 }

// extents is a sorted list of disjoint, non-adjacent spans.
type extents []span

func (e extents) clone() extents { return append(extents(nil), e...) }

// add merges [off, end) into e.
func (e extents) add(off, end int64) extents {
	if off >= end {
		return e
	}
	// First span whose end >= off (could merge with it).
	i := sort.Search(len(e), func(i int) bool { return e[i].end >= off })
	j := i
	for j < len(e) && e[j].off <= end {
		off = min(off, e[j].off)
		end = max(end, e[j].end)
		j++
	}
	out := make(extents, 0, len(e)-(j-i)+1)
	out = append(out, e[:i]...)
	out = append(out, span{off, end})
	out = append(out, e[j:]...)
	return out
}

// pieces splits [off, end) into consecutive covered / uncovered parts.
func (e extents) pieces(off, end int64, fn func(off, end int64, covered bool)) {
	if off >= end {
		return
	}
	pos := off
	for _, s := range e {
		if s.end <= pos {
			continue
		}
		if s.off >= end {
			break
		}
		if s.off > pos {
			fn(pos, s.off, false)
			pos = s.off
		}
		e := min(s.end, end)
		fn(pos, e, true)
		pos = e
		if pos >= end {
			return
		}
	}
	if pos < end {
		fn(pos, end, false)
	}
}

// Sidecar files hold an append-only list of (off, end) little-endian u32 pairs.

func encodeSpans(spans ...span) []byte {
	b := make([]byte, 0, 8*len(spans))
	for _, s := range spans {
		b = binary.LittleEndian.AppendUint32(b, uint32(s.off))
		b = binary.LittleEndian.AppendUint32(b, uint32(s.end))
	}
	return b
}

func readSidecar(path string) (extents, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var e extents = extents{}
	for len(b) >= 8 { // a torn trailing record is ignored
		off := int64(binary.LittleEndian.Uint32(b))
		end := int64(binary.LittleEndian.Uint32(b[4:]))
		e = e.add(off, end)
		b = b[8:]
	}
	return e, nil
}

func appendFile(path string, data []byte) error {
	fh, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	_, err = fh.Write(data)
	if cerr := fh.Close(); err == nil {
		err = cerr
	}
	return err
}

// covers reports whether [off, end) is entirely inside e.
func (e extents) covers(off, end int64) bool {
	all := true
	e.pieces(off, end, func(_, _ int64, covered bool) { all = all && covered })
	return all
}
