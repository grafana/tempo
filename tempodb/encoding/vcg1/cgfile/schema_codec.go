package cgfile

import (
	"errors"
	"fmt"
)

func putOpt(out []byte, v int) []byte {
	if v < 0 {
		return putUvarint(out, 0)
	}
	return putUvarint(out, uint64(v)+1)
}

func (c *cursor) opt() int { return int(c.uvarint()) - 1 }

// Append encodes the schema into out.
func (s *FileSchema) Append(out []byte) []byte {
	out = putUvarint(out, uint64(len(s.Tables)))
	for _, t := range s.Tables {
		out = putBytes(out, []byte(t.Name))
		out = putUvarint(out, uint64(len(t.Cols)))
		for _, c := range t.Cols {
			out = putBytes(out, []byte(c.Name))
			if c.Semi {
				out = append(out, 1)
				continue
			}
			f := byte(0)
			if c.Nullable {
				f |= 1
			}
			if c.Zone {
				f |= 2
			}
			out = append(out, 0, byte(c.Phys), c.Enc, f)
		}
		out = putUvarint(out, uint64(len(t.Groups)))
		for _, g := range t.Groups {
			out = putBytes(out, []byte(g.Name))
			out = putUvarint(out, uint64(len(g.Cols)))
			for _, x := range g.Cols {
				out = putUvarint(out, uint64(x))
			}
			out = append(out, g.Enc)
			if g.Enc == GroupSemiKeyMajor {
				out = putUvarint(out, uint64(len(g.Carry)))
				for _, x := range g.Carry {
					out = putUvarint(out, uint64(x))
				}
			}
			out = putOpt(out, g.PageBytes)
			out = putOpt(out, g.ChunkBytes)
			out = putOpt(out, g.Flush)
			out = putOpt(out, g.CutWith)
		}
	}
	return out
}

// DecodeFileSchema decodes a FileSchema from raw bytes.
func DecodeFileSchema(raw []byte) (*FileSchema, error) {
	c := &cursor{b: raw}
	s, err := decodeFileSchema(c, len(raw))
	if err != nil {
		return nil, err
	}
	if !c.done() {
		return nil, fmt.Errorf("cgfile: schema has %d trailing bytes", len(raw)-c.p)
	}
	return s, nil
}

func decodeFileSchema(c *cursor, bound int) (*FileSchema, error) {
	n := func() int {
		v := c.uvarint()
		if v > uint64(bound) {
			c.err = errShort
			return 0
		}
		return int(v)
	}
	s := &FileSchema{Tables: make([]FileTable, n())}
	for ti := range s.Tables {
		t := &s.Tables[ti]
		t.Name = string(c.bytes())
		t.Cols = make([]FileCol, n())
		for ci := range t.Cols {
			col := &t.Cols[ci]
			col.Name = string(c.bytes())
			switch c.u8() {
			case 0:
				p := Phys(c.u8())
				if p > PhysBytes && c.err == nil {
					return nil, fmt.Errorf("cgfile: schema column %s.%s: bad phys %d", t.Name, col.Name, p)
				}
				col.Phys, col.Enc = p, c.u8()
				if col.Enc > ColEncDictInt && c.err == nil {
					return nil, fmt.Errorf("cgfile: schema column %s.%s: bad encoding %d", t.Name, col.Name, col.Enc)
				}
				f := c.u8()
				if f&^3 != 0 && c.err == nil {
					return nil, fmt.Errorf("cgfile: schema column %s.%s: unknown flags 0x%x", t.Name, col.Name, f)
				}
				col.Nullable, col.Zone = f&1 != 0, f&2 != 0
			case 1:
				col.Semi = true
			default:
				if c.err == nil {
					return nil, errors.New("cgfile: schema column: bad kind")
				}
			}
		}
		t.Groups = make([]FileGroup, n())
		for gi := range t.Groups {
			g := &t.Groups[gi]
			g.Name = string(c.bytes())
			g.Cols = make([]int, n())
			if len(g.Cols) == 0 && c.err == nil {
				return nil, fmt.Errorf("cgfile: schema group %s.%s: no columns", t.Name, g.Name)
			}
			for i := range g.Cols {
				g.Cols[i] = n()
			}
			g.Enc = c.u8()
			switch g.Enc {
			case GroupStructured, GroupSemiRowMajor:
			case GroupSemiKeyMajor:
				for k := n(); k > 0; k-- {
					g.Carry = append(g.Carry, n())
				}
			default:
				if c.err == nil {
					return nil, fmt.Errorf("cgfile: schema group %s.%s: bad encoding %d", t.Name, g.Name, g.Enc)
				}
			}
			g.PageBytes, g.ChunkBytes, g.Flush, g.CutWith = c.opt(), c.opt(), c.opt(), c.opt()
			for _, x := range append(append([]int(nil), g.Cols...), g.Carry...) {
				if x >= len(t.Cols) && c.err == nil {
					return nil, fmt.Errorf("cgfile: schema group %s.%s: no column %d", t.Name, g.Name, x)
				}
			}
		}
	}
	if c.err != nil {
		return nil, c.err
	}
	return s, nil
}
