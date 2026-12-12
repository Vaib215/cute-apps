package tg

// upload.getFile rules without the precise flag
// (https://core.telegram.org/api/files#downloading-files):
//   - offset divisible by 4 KiB,
//   - limit divisible by 4 KiB, and 1 MiB divisible by limit,
//   - the part must not cross a 1 MiB boundary:
//     offset/1MiB == (offset+limit-1)/1MiB.
//
// With limit a power of two in [4 KiB, 1 MiB] and offset a multiple of limit,
// all three hold, so every window planned here is aligned that way.
const (
	minPart = 4 << 10
	maxPart = 1 << 20
)

// window is one upload.getFile request plus the slice of its answer that the
// caller wants.
type window struct {
	Offset int64 // request offset (multiple of Limit)
	Limit  int   // request limit (power of two, 4 KiB..1 MiB)
	Skip   int   // bytes of the answer before the wanted data
	N      int   // wanted bytes from Skip
	Dst    int64 // where those bytes go in the result, relative to off
}

// planWindows returns aligned getFile windows covering [off, off+length).
// It issues one window per 1 MiB block touched, each the smallest aligned
// power-of-two part that covers the wanted bytes inside that block, so small
// reads cost small requests and large reads cost whole 1 MiB parts.
func planWindows(off, length int64) []window {
	if length <= 0 || off < 0 {
		return nil
	}
	end := off + length
	var out []window
	for a := off; a < end; {
		block := a / maxPart * maxPart
		b := min(end, block+maxPart) // exclusive end of wanted bytes in this block
		l := int64(minPart)
		for a/l != (b-1)/l {
			l *= 2
		}
		start := a / l * l
		out = append(out, window{
			Offset: start,
			Limit:  int(l),
			Skip:   int(a - start),
			N:      int(b - a),
			Dst:    a - off,
		})
		a = b
	}
	return out
}

// valid reports whether w obeys the getFile rules without precise.
func (w window) valid() bool {
	l := int64(w.Limit)
	return l > 0 && w.Offset >= 0 &&
		w.Offset%minPart == 0 && l%minPart == 0 && maxPart%l == 0 &&
		w.Offset/maxPart == (w.Offset+l-1)/maxPart
}
