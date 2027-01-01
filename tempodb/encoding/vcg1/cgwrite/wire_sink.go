package cgwrite

import "io"

// sink buffers writes and flushes them in parts of at least Part bytes (the last part may be
// smaller), so object-store appends see few, large writes. Once a write error occurs, err is
// sticky and all subsequent Write and Flush calls return it without advancing Pos.
type sink struct {
	W    io.Writer
	Buf  []byte
	Part int
	Pos  uint64 // bytes written so far (the offset of the next write)
	err  error
}

// newSink returns a sink writing to w in parts of size part.
func newSink(w io.Writer, part int) *sink {
	return &sink{W: w, Part: part}
}

// Write appends b to the buffer, flushing if it reaches Part bytes, and returns the starting
// file offset of b.
func (s *sink) Write(b []byte) (uint64, error) {
	if s.err != nil {
		return 0, s.err
	}
	off := s.Pos
	s.Buf = append(s.Buf, b...)
	if len(s.Buf) >= s.Part {
		if err := s.Flush(); err != nil {
			return 0, err
		}
	}
	s.Pos += uint64(len(b))
	return off, nil
}

// Flush writes any buffered bytes to the underlying writer.
func (s *sink) Flush() error {
	if s.err != nil {
		return s.err
	}
	if len(s.Buf) == 0 {
		return nil
	}
	n, err := s.W.Write(s.Buf)
	if err == nil && n != len(s.Buf) {
		err = io.ErrShortWrite
	}
	s.Buf = s.Buf[:0]
	if err != nil {
		s.err = err
		return err
	}
	return nil
}
