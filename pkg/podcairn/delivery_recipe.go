package podcairn

import (
	"encoding/binary"
	"io"
	"sort"
)

// A repaired copy is not stored a second time. Its recipe lists, in order,
// ranges of the unchanged original and the few bytes that replace something in
// between, and the copy is assembled from both whenever it is read.
type deliveryRecipe struct {
	parts  []recipePart
	starts []int64 // position of each part in the copy
	size   int64

	literals int64 // bytes in all literal parts
	over     bool  // the bounds were exceeded, and nothing more is collected
	lost     int64 // milliseconds of audio that may be missing or are silent
}

type recipePart struct {
	kind   byte
	offset int64 // in the original, for recipeKeep
	length int64
	data   []byte // for recipeLiteral
	fill   byte   // for recipeFill
}

const (
	recipeKeep    = 0
	recipeLiteral = 1
	recipeFill    = 2

	// A file that needs more than this is too damaged to be repaired. The
	// bounds hold while a recipe is collected, whatever the file makes of it,
	// and keep the assembling of a copy cheap.
	maxRecipeParts = 1 << 16
	maxRecipeBytes = 1 << 20
)

func (r *deliveryRecipe) add(p recipePart) {
	if p.length <= 0 || r.over {
		return
	}
	if p.kind == recipeLiteral {
		if r.literals += p.length; r.literals > maxRecipeBytes {
			r.exceed()
			return
		}
	}
	if n := len(r.parts); n > 0 {
		last := &r.parts[n-1]
		switch {
		case p.kind == recipeKeep && last.kind == recipeKeep && last.offset+last.length == p.offset:
			last.length += p.length
			r.size += p.length
			return
		case p.kind == recipeLiteral && last.kind == recipeLiteral:
			last.data = append(last.data, p.data...)
			last.length += p.length
			r.size += p.length
			return
		}
	}
	if len(r.parts) == maxRecipeParts {
		r.exceed()
		return
	}
	r.parts, r.starts = append(r.parts, p), append(r.starts, r.size)
	r.size += p.length
}

func (r *deliveryRecipe) exceed() { *r = deliveryRecipe{over: true} }

func (r *deliveryRecipe) keep(from, to int64) {
	r.add(recipePart{kind: recipeKeep, offset: from, length: to - from})
}

func (r *deliveryRecipe) literal(b []byte) {
	if len(b) > maxRecipeBytes {
		r.exceed()
		return
	}
	r.add(recipePart{kind: recipeLiteral, length: int64(len(b)), data: append([]byte(nil), b...)})
}

func (r *deliveryRecipe) fill(b byte, n int64) {
	r.add(recipePart{kind: recipeFill, length: n, fill: b})
}

func (r *deliveryRecipe) append(o *deliveryRecipe) {
	if o.over {
		r.exceed()
		return
	}
	for _, p := range o.parts {
		p.data = p.data[:len(p.data):len(p.data)] // o keeps its own
		r.add(p)
	}
	r.lost += o.lost
}

// identical reports whether the copy would be the original itself.
func (r *deliveryRecipe) identical(original int64) bool {
	return len(r.parts) == 1 && r.parts[0].kind == recipeKeep && r.parts[0].offset == 0 && r.size == original
}

// kept is the number of bytes taken from the original.
func (r *deliveryRecipe) kept() (n int64) {
	for _, p := range r.parts {
		if p.kind == recipeKeep {
			n += p.length
		}
	}
	return n
}

func (r *deliveryRecipe) encode() ([]byte, error) {
	if len(r.parts) == 0 || r.size > maxEpisodeBytes {
		return nil, errMediaInspectionLimit
	}
	var b []byte
	for _, p := range r.parts {
		if int64(len(b))+int64(len(p.data)) > maxRecipeBytes {
			return nil, errMediaInspectionLimit
		}
		b = append(b, p.kind)
		if p.kind == recipeKeep {
			b = binary.AppendUvarint(b, uint64(p.offset))
		}
		b = binary.AppendUvarint(b, uint64(p.length))
		switch p.kind {
		case recipeLiteral:
			b = append(b, p.data...)
		case recipeFill:
			b = append(b, p.fill)
		}
		if len(b) > maxRecipeBytes {
			return nil, errMediaInspectionLimit
		}
	}
	return b, nil
}

// decodeRecipe reads a stored recipe for an original of the given size. The
// catalogue is trusted no further than any other input: every range has to lie
// inside the original.
func decodeRecipe(b []byte, original int64) (*deliveryRecipe, error) {
	if len(b) == 0 || len(b) > maxRecipeBytes {
		return nil, errCatalogue
	}
	r := &deliveryRecipe{}
	number := func() (int64, bool) {
		v, n := binary.Uvarint(b)
		if n <= 0 || v > uint64(maxEpisodeBytes) {
			return 0, false
		}
		b = b[n:]
		return int64(v), true
	}
	for len(b) > 0 {
		if len(r.parts) == maxRecipeParts {
			return nil, errCatalogue
		}
		p := recipePart{kind: b[0]}
		b = b[1:]
		var ok bool
		if p.kind == recipeKeep {
			if p.offset, ok = number(); !ok {
				return nil, errCatalogue
			}
		}
		if p.length, ok = number(); !ok || p.length == 0 || p.length > maxEpisodeBytes-r.size {
			return nil, errCatalogue
		}
		switch p.kind {
		case recipeKeep:
			if p.offset > original || p.length > original-p.offset {
				return nil, errCatalogue
			}
		case recipeLiteral:
			if p.length > int64(len(b)) {
				return nil, errCatalogue
			}
			p.data, b = b[:p.length], b[p.length:]
		case recipeFill:
			if len(b) == 0 {
				return nil, errCatalogue
			}
			p.fill, b = b[0], b[1:]
		default:
			return nil, errCatalogue
		}
		r.parts, r.starts = append(r.parts, p), append(r.starts, r.size)
		r.size += p.length
	}
	return r, nil
}

// assembledMedia is the repaired copy as a readable whole.
type assembledMedia struct {
	original io.ReaderAt
	recipe   *deliveryRecipe
}

func (v assembledMedia) ReadAt(b []byte, at int64) (int, error) {
	if at < 0 {
		return 0, errInspectionUncertain
	}
	r := v.recipe
	i := sort.Search(len(r.starts), func(i int) bool { return r.starts[i] > at }) - 1
	done := 0
	for ; done < len(b); i++ {
		if at >= r.size {
			return done, io.EOF
		}
		p := &r.parts[i]
		skip := at - r.starts[i]
		out := b[done:][:min(int64(len(b)-done), p.length-skip)]
		switch p.kind {
		case recipeKeep:
			if n, e := v.original.ReadAt(out, p.offset+skip); n != len(out) {
				if e == nil || e == io.EOF {
					// The original is shorter than when it was examined.
					e = io.ErrUnexpectedEOF
				}
				return done + n, e
			}
		case recipeLiteral:
			copy(out, p.data[skip:])
		default:
			for k := range out {
				out[k] = p.fill
			}
		}
		done += len(out)
		at += int64(len(out))
	}
	return done, nil
}
