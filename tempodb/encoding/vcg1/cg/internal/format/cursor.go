package format

import (
	"encoding/binary"
	"errors"
)

// ErrShort is returned when binary input is truncated.
var ErrShort = errors.New("cg: truncated input")

// Cursor reads binary footer/section fields with a sticky error: after the first failure
// every read returns zero and Err is preserved.
type Cursor struct {
	B   []byte
	P   int
	Err error
}

func (c *Cursor) Fail(err error) {
	if c.Err == nil {
		c.Err = err
	}
	c.P = len(c.B)
}

func (c *Cursor) Uvarint() uint64 {
	if c.Err != nil {
		return 0
	}
	v, n := binary.Uvarint(c.B[c.P:])
	if n <= 0 {
		c.Fail(ErrShort)
		return 0
	}
	c.P += n
	return v
}

func (c *Cursor) U32() uint32 {
	v := c.Uvarint()
	if v > 1<<32-1 {
		c.Fail(errors.New("cg: varint overflows u32"))
		return 0
	}
	return uint32(v)
}

func (c *Cursor) Svarint() int64 {
	u := c.Uvarint()
	return int64(u>>1) ^ -int64(u&1)
}

func (c *Cursor) U8() byte {
	if c.Err != nil {
		return 0
	}
	if c.P >= len(c.B) {
		c.Fail(ErrShort)
		return 0
	}
	v := c.B[c.P]
	c.P++
	return v
}

// Bytes returns a length-prefixed byte slice (a sub-slice of the input).
func (c *Cursor) Bytes() []byte {
	n := c.Uvarint()
	if c.Err != nil {
		return nil
	}
	if n > uint64(len(c.B)-c.P) {
		c.Fail(ErrShort)
		return nil
	}
	v := c.B[c.P : c.P+int(n) : c.P+int(n)]
	c.P += int(n)
	return v
}

func (c *Cursor) Done() bool { return c.P == len(c.B) }

func PutUvarint(b []byte, v uint64) []byte { return binary.AppendUvarint(b, v) }
func PutVarint(b []byte, v int64) []byte   { return binary.AppendVarint(b, v) }
func PutBytes(b, v []byte) []byte          { return append(binary.AppendUvarint(b, uint64(len(v))), v...) }
