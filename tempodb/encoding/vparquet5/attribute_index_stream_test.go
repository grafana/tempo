package vparquet5

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestStreamAttributeIndexRun(t *testing.T) {
	entries := make([]attributeIndexEntry, 40)
	for i := range entries {
		entries[i] = attributeIndexEntry{valueType: attributeIndexString, rowGroup: uint32(i / 10), stringValue: fmt.Sprintf("value-%02d", i)}
	}
	// A repeated value keeps the dictionary-encoded case representative too.
	entries[39].stringValue = entries[0].stringValue

	for _, dictionary := range []bool{true, false} {
		t.Run(map[bool]string{true: "dictionary", false: "raw"}[dictionary], func(t *testing.T) {
			payload, _, err := encodeAttributeIndexRun(entries, dictionary)
			require.NoError(t, err)

			var got []string
			stop, err := streamAttributeIndexRun(payload, attributeIndexString, dictionary, uint64(len(entries)), 10, 20, func(entry attributeIndexEntry) bool {
				got = append(got, entry.stringValue)
				return false
			})
			require.NoError(t, err)
			require.False(t, stop)
			require.Len(t, got, 10)
			for i := range got {
				require.Equal(t, entries[i+10].stringValue, got[i])
			}
		})
	}
}

func TestStreamAttributeIndexRunStopsEarly(t *testing.T) {
	payload, _, err := encodeAttributeIndexRun([]attributeIndexEntry{
		{valueType: attributeIndexInt, intValue: 1},
		{valueType: attributeIndexInt, intValue: 2},
	}, true)
	require.NoError(t, err)

	calls := 0
	stop, err := streamAttributeIndexRun(payload, attributeIndexInt, true, 2, 0, 2, func(attributeIndexEntry) bool {
		calls++
		return true
	})
	require.NoError(t, err)
	require.True(t, stop)
	require.Equal(t, 1, calls)
}

func BenchmarkAttributeIndexValueDecoding(b *testing.B) {
	for _, dictionary := range []bool{true, false} {
		b.Run(map[bool]string{true: "dictionary", false: "raw"}[dictionary], func(b *testing.B) {
			entries := make([]attributeIndexEntry, 10_000)
			for i := range entries {
				entries[i] = attributeIndexEntry{valueType: attributeIndexString, stringValue: fmt.Sprintf("value-%02d", i%1000)}
			}
			payload, _, err := encodeAttributeIndexRun(entries, dictionary)
			require.NoError(b, err)

			b.Run("slice", func(b *testing.B) {
				for b.Loop() {
					decoded, err := decodeAttributeIndexRun(payload, attributeIndexString, dictionary, uint64(len(entries)))
					if err != nil {
						b.Fatal(err)
					}
					_ = decoded
				}
			})
			b.Run("stream", func(b *testing.B) {
				for b.Loop() {
					_, err := streamAttributeIndexRun(payload, attributeIndexString, dictionary, uint64(len(entries)), 0, uint64(len(entries)), func(attributeIndexEntry) bool { return false })
					if err != nil {
						b.Fatal(err)
					}
				}
			})
		})
	}
}

func TestStreamAttributeIndexDictionaryWithoutValues(t *testing.T) {
	payload, _, err := encodeAttributeIndexRun([]attributeIndexEntry{
		{valueType: attributeIndexString, stringValue: "one"},
		{valueType: attributeIndexString, stringValue: "two"},
		{valueType: attributeIndexString, stringValue: "one"},
	}, true)
	require.NoError(t, err)
	payload.valuesData = nil
	payload.valuesRawLength = 0

	var got []string
	stop, err := streamAttributeIndexDictionary(payload, attributeIndexString, func(entry attributeIndexEntry) bool {
		got = append(got, entry.stringValue)
		return false
	})
	require.NoError(t, err)
	require.False(t, stop)
	require.Equal(t, []string{"one", "two"}, got)
}
