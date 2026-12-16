package format

import (
	"errors"
	"fmt"
)

// Column encodings recorded in the footer schema (CG v4).
const (
	ColEncDictStr     = 0
	ColEncRawBytes    = 1
	ColEncDeltaInt    = 2
	ColEncPlainInt    = 3
	ColEncPlainDouble = 4
	ColEncPlainBool   = 5
	ColEncDictInt     = 6
)

// Group encodings recorded in the footer schema.
const (
	GroupStructured   = 0
	GroupSemiRowMajor = 1
	GroupSemiKeyMajor = 2
)

// FileCol is one column of a schema table: scalar, or semi-structured.
type FileCol struct {
	Name     string
	Semi     bool
	Phys     Phys
	Enc      uint8
	Nullable bool
	Zone     bool
}

// FileGroup is one column group of a schema table. Optional sizes are -1 when unset.
type FileGroup struct {
	Name                         string
	Cols                         []int
	Enc                          uint8
	Carry                        []int // key-major: carried integer column indices
	PageBytes, ChunkBytes, Flush int
	CutWith                      int
}

// FileTable is one table of a schema.
type FileTable struct {
	Name   string
	Cols   []FileCol
	Groups []FileGroup
}

// FileSchema is the self-describing schema stored in the file footer.
type FileSchema struct {
	Tables []FileTable
}

func putOpt(out []byte, v int) []byte {
	if v < 0 {
		return PutUvarint(out, 0)
	}
	return PutUvarint(out, uint64(v)+1)
}

func optInt(c *Cursor) int { return int(c.Uvarint()) - 1 }

// Append encodes the schema into out.
func (s *FileSchema) Append(out []byte) []byte {
	out = PutUvarint(out, uint64(len(s.Tables)))
	for _, t := range s.Tables {
		out = PutBytes(out, []byte(t.Name))
		out = PutUvarint(out, uint64(len(t.Cols)))
		for _, c := range t.Cols {
			out = PutBytes(out, []byte(c.Name))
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
		out = PutUvarint(out, uint64(len(t.Groups)))
		for _, g := range t.Groups {
			out = PutBytes(out, []byte(g.Name))
			out = PutUvarint(out, uint64(len(g.Cols)))
			for _, x := range g.Cols {
				out = PutUvarint(out, uint64(x))
			}
			out = append(out, g.Enc)
			if g.Enc == GroupSemiKeyMajor {
				out = PutUvarint(out, uint64(len(g.Carry)))
				for _, x := range g.Carry {
					out = PutUvarint(out, uint64(x))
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
	c := &Cursor{B: raw}
	s, err := DecodeFileSchemaCursor(c, len(raw))
	if err != nil {
		return nil, err
	}
	if !c.Done() {
		return nil, fmt.Errorf("cg: schema has %d trailing bytes", len(raw)-c.P)
	}
	return s, nil
}

// DecodeFileSchemaCursor decodes a FileSchema from an active Cursor.
func DecodeFileSchemaCursor(c *Cursor, bound int) (*FileSchema, error) {
	n := func() int {
		v := c.Uvarint()
		if v > uint64(bound) {
			c.Err = ErrShort
			return 0
		}
		return int(v)
	}
	s := &FileSchema{Tables: make([]FileTable, n())}
	for ti := range s.Tables {
		t := &s.Tables[ti]
		t.Name = string(c.Bytes())
		t.Cols = make([]FileCol, n())
		for ci := range t.Cols {
			col := &t.Cols[ci]
			col.Name = string(c.Bytes())
			switch c.U8() {
			case 0:
				p := Phys(c.U8())
				if p > PhysBytes && c.Err == nil {
					return nil, fmt.Errorf("cg: schema column %s.%s: bad phys %d", t.Name, col.Name, p)
				}
				col.Phys, col.Enc = p, c.U8()
				f := c.U8()
				if f&^3 != 0 && c.Err == nil {
					return nil, fmt.Errorf("cg: schema column %s.%s: unknown flags 0x%x", t.Name, col.Name, f)
				}
				col.Nullable, col.Zone = f&1 != 0, f&2 != 0
			case 1:
				col.Semi = true
			default:
				if c.Err == nil {
					return nil, errors.New("cg: schema column: bad kind")
				}
			}
		}
		t.Groups = make([]FileGroup, n())
		for gi := range t.Groups {
			g := &t.Groups[gi]
			g.Name = string(c.Bytes())
			g.Cols = make([]int, n())
			for i := range g.Cols {
				g.Cols[i] = n()
			}
			g.Enc = c.U8()
			switch g.Enc {
			case GroupStructured, GroupSemiRowMajor:
			case GroupSemiKeyMajor:
				for k := n(); k > 0; k-- {
					g.Carry = append(g.Carry, n())
				}
			default:
				if c.Err == nil {
					return nil, fmt.Errorf("cg: schema group %s.%s: bad encoding %d", t.Name, g.Name, g.Enc)
				}
			}
			g.PageBytes, g.ChunkBytes, g.Flush, g.CutWith = optInt(c), optInt(c), optInt(c), optInt(c)
			for _, x := range append(append([]int(nil), g.Cols...), g.Carry...) {
				if x >= len(t.Cols) && c.Err == nil {
					return nil, fmt.Errorf("cg: schema group %s.%s: no column %d", t.Name, g.Name, x)
				}
			}
		}
	}
	if c.Err != nil {
		return nil, c.Err
	}
	return s, nil
}
