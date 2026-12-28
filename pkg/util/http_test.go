package util

import (
	"bytes"
	"testing"

	"github.com/gogo/protobuf/proto"
	"github.com/gogo/protobuf/types"
	"github.com/klauspost/compress/snappy"
	"github.com/stretchr/testify/require"
)

type optionalBufferReader struct {
	*bytes.Reader
	buffer      *bytes.Buffer
	bufferCalls int
}

func (r *optionalBufferReader) BytesBuffer() *bytes.Buffer {
	r.bufferCalls++
	return r.buffer
}

func TestParseProtoReaderOptionalBuffer(t *testing.T) {
	want := &types.StringValue{Value: "test payload"}
	data, err := proto.Marshal(want)
	require.NoError(t, err)
	compressed := snappy.Encode(nil, data)

	for _, tc := range []struct {
		name      string
		buffer    *bytes.Buffer
		remaining int
	}{
		{"nil buffer falls back to Read", nil, 0},
		{"available buffer bypasses Read", bytes.NewBuffer(compressed), len(compressed)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &optionalBufferReader{Reader: bytes.NewReader(compressed), buffer: tc.buffer}
			var got types.StringValue
			err := ParseProtoReader(t.Context(), r, len(compressed), 1024, &got, RawSnappy)
			require.NoError(t, err)
			require.Equal(t, want.Value, got.Value)
			require.Equal(t, tc.remaining, r.Len())
			require.Equal(t, 1, r.bufferCalls)
		})
	}
}
