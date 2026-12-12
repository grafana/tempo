package vparquet5

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/grafana/tempo/v3/pkg/util"
	"github.com/grafana/tempo/v3/tempodb/encoding/common"
)

type intIterator []*uint8 // making this a pointer makes the below code a little gross but allows multiblockiterator to treat all types as nillable

func (i *intIterator) Next(_ context.Context) (common.ID, *uint8, error) {
	s := *i
	if len(s) == 0 {
		return nil, nil, io.EOF
	}
	ret := s[0]
	*i = s[1:]
	return []byte{*ret}, ret, nil
}

func (i *intIterator) Close() {}

func (i *intIterator) peekNextID(_ context.Context) (common.ID, error) { //nolint:unused //this is being marked as unused, but it's literally used about 30 lines south
	s := *i
	if len(s) == 0 {
		return nil, io.EOF
	}

	return []byte{*s[0]}, nil
}

func TestMultiBlockIterator(t *testing.T) {
	ptr := func(n uint8) *uint8 {
		return &n
	}

	tcs := []struct {
		iters    []*intIterator
		expected []uint8
	}{
		{
			iters:    []*intIterator{{}},
			expected: []uint8{},
		},
		{
			iters:    []*intIterator{{}, {}},
			expected: []uint8{},
		},
		{
			iters:    []*intIterator{{ptr(1), ptr(2), ptr(3)}, {ptr(4), ptr(5), ptr(6)}},
			expected: []uint8{1, 2, 3, 4, 5, 6},
		},
		{
			iters:    []*intIterator{{ptr(1), ptr(3), ptr(5)}, {ptr(2), ptr(4), ptr(6)}},
			expected: []uint8{1, 2, 3, 4, 5, 6},
		},
		{
			iters:    []*intIterator{{ptr(1), ptr(3)}, {ptr(2), ptr(6)}, {ptr(4), ptr(5)}},
			expected: []uint8{1, 2, 3, 4, 5, 6},
		},
		{
			iters:    []*intIterator{{ptr(1), ptr(3)}, {ptr(1), ptr(6)}, {ptr(4), ptr(6)}},
			expected: []uint8{1, 3, 4, 6},
		},
	}

	for _, tc := range tcs {
		bookmarks := make([]*bookmark[*uint8], 0, len(tc.iters))
		for _, iter := range tc.iters {
			bookmarks = append(bookmarks, newBookmark[*uint8](iter))
		}

		mbi := newMultiblockIterator(bookmarks, func(i []*uint8) (*uint8, error) {
			return i[0], nil
		})
		defer mbi.Close()

		ctx := context.Background()
		for {
			id, val, err := mbi.Next(ctx)
			if errors.Is(err, io.EOF) {
				break
			}
			require.NoError(t, err)
			require.Equal(t, common.ID([]byte{tc.expected[0]}), id)
			require.Equal(t, tc.expected[0], *val)
			tc.expected = tc.expected[1:]
		}
		require.Len(t, tc.expected, 0)
	}
}

type mockBookmarkIterator struct {
	items       []uint8
	peekErr     error
	nextErr     error
	unsupported bool
	eofAsNil    bool
}

func (m *mockBookmarkIterator) Next(_ context.Context) (common.ID, *uint8, error) {
	if len(m.items) == 0 {
		if m.nextErr != nil {
			return nil, nil, m.nextErr
		}
		if m.eofAsNil {
			return nil, nil, nil
		}
		return nil, nil, io.EOF
	}
	v := m.items[0]
	m.items = m.items[1:]
	return []byte{v}, &v, nil
}

func (m *mockBookmarkIterator) Close() {}

func (m *mockBookmarkIterator) peekNextID(_ context.Context) (common.ID, error) { //nolint:unused // required to satisfy bookmarkIterator
	if m.unsupported {
		return nil, util.ErrUnsupported
	}
	if len(m.items) == 0 {
		if m.peekErr != nil {
			return nil, m.peekErr
		}
		if m.eofAsNil {
			return nil, nil
		}
		return nil, io.EOF
	}
	return []byte{m.items[0]}, nil
}

func TestMultiBlockIteratorErrors(t *testing.T) {
	errRead := errors.New("storage read failed")

	tests := []struct {
		name     string
		iters    []*mockBookmarkIterator
		wantVals []uint8
		wantErr  error
	}{
		{
			name:     "single bookmark peekNextID error",
			iters:    []*mockBookmarkIterator{{peekErr: errRead}},
			wantVals: []uint8{},
			wantErr:  errRead,
		},
		{
			name:     "single bookmark Next error when peekNextID unsupported",
			iters:    []*mockBookmarkIterator{{unsupported: true, nextErr: errRead}},
			wantVals: []uint8{},
			wantErr:  errRead,
		},
		{
			name: "last active bookmark fails on peekNextID after others exhausted",
			iters: []*mockBookmarkIterator{
				{items: []uint8{1}},
				{items: []uint8{2}, peekErr: errRead},
			},
			wantVals: []uint8{1, 2},
			wantErr:  errRead,
		},
		{
			name: "last active bookmark fails on Next after others exhausted",
			iters: []*mockBookmarkIterator{
				{items: []uint8{1}, unsupported: true, eofAsNil: true},
				{items: []uint8{2}, unsupported: true, nextErr: errRead},
			},
			wantVals: []uint8{1, 2},
			wantErr:  errRead,
		},
		{
			name: "failing bookmark on peekNextID while another bookmark active",
			iters: []*mockBookmarkIterator{
				{items: []uint8{1, 3}},
				{items: []uint8{2}, peekErr: errRead},
			},
			wantVals: []uint8{1, 2},
			wantErr:  errRead,
		},
		{
			name: "failing bookmark on Next while another bookmark active",
			iters: []*mockBookmarkIterator{
				{items: []uint8{1, 3}, unsupported: true},
				{items: []uint8{2}, unsupported: true, nextErr: errRead},
			},
			wantVals: []uint8{1, 2},
			wantErr:  errRead,
		},
		{
			name: "all bookmarks exhausted with ErrUnsupported and io.EOF",
			iters: []*mockBookmarkIterator{
				{items: []uint8{1}, unsupported: true},
				{items: []uint8{2}, unsupported: true},
			},
			wantVals: []uint8{1, 2},
			wantErr:  io.EOF,
		},
		{
			name: "all bookmarks exhausted with ErrUnsupported and nil",
			iters: []*mockBookmarkIterator{
				{items: []uint8{1}, unsupported: true, eofAsNil: true},
				{items: []uint8{2}, unsupported: true, eofAsNil: true},
			},
			wantVals: []uint8{1, 2},
			wantErr:  io.EOF,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bookmarks := make([]*bookmark[*uint8], 0, len(tt.iters))
			for _, iter := range tt.iters {
				bookmarks = append(bookmarks, newBookmark[*uint8](iter))
			}

			mbi := newMultiblockIterator(bookmarks, func(i []*uint8) (*uint8, error) {
				return i[0], nil
			})
			defer mbi.Close()

			ctx := context.Background()
			got := make([]uint8, 0, len(tt.wantVals))
			var gotErr error
			for {
				id, val, err := mbi.Next(ctx)
				if err != nil {
					gotErr = err
					break
				}
				require.NotNil(t, val)
				require.Equal(t, common.ID([]byte{*val}), id)
				got = append(got, *val)
			}

			require.ErrorIs(t, gotErr, tt.wantErr)
			require.Equal(t, tt.wantVals, got)
		})
	}
}
