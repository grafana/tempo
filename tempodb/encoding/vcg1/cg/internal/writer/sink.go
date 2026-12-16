package writer

import "io"

// Sink buffers writes and flushes them in parts of at least Part bytes (the last part may be
// smaller), so object-store appends see few, large writes.
type Sink struct {
	W    io.Writer
	Buf  []byte
	Part int
	Pos  uint64 // bytes written so far (the offset of the next write)
}

// New returns a Sink writing to w in parts of size part.
func NewSink(w io.Writer, part int) *Sink {
	return &Sink{W: w, Part: part}
}

// Write appends b to the buffer, flushing if it reaches Part bytes, and returns the starting
// file offset of b.
func (s *Sink) Write(b []byte) (uint64, error) {
	off := s.Pos
	s.Pos += uint64(len(b))
	s.Buf = append(s.Buf, b...)
	if len(s.Buf) >= s.Part {
		return off, s.Flush()
	}
	return off, nil
}

// Flush writes any buffered bytes to the underlying writer.
func (s *Sink) Flush() error {
	if len(s.Buf) == 0 {
		return nil
	}
	_, err := s.W.Write(s.Buf)
	s.Buf = s.Buf[:0]
	return err
}
