package vparquet5

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func collectStreamAttributeIndexRun(payload attributeIndexRunPayload, valueType attributeIndexValueType, dictionary bool, entryCount uint64) ([]attributeIndexEntry, error) {
	var entries []attributeIndexEntry
	_, err := streamAttributeIndexRun(payload, valueType, dictionary, entryCount, 0, entryCount, func(entry attributeIndexEntry) bool {
		if entry.valueType == attributeIndexString {
			entry.stringValue = strings.Clone(entry.stringValue)
		}
		entries = append(entries, entry)
		return false
	})
	return entries, err
}

func TestAttributeIndexRunRoundTrip(t *testing.T) {
	entries := []attributeIndexEntry{
		{key: "key", scope: attributeIndexScopeSpan, valueType: attributeIndexString, rowGroup: 2, stringValue: "one"},
		{key: "key", scope: attributeIndexScopeSpan, valueType: attributeIndexString, rowGroup: 2, stringValue: "two"},
		{key: "key", scope: attributeIndexScopeSpan, valueType: attributeIndexString, rowGroup: 3, stringValue: "one"},
	}

	for _, dictionary := range []bool{true, false} {
		t.Run(map[bool]string{true: "dictionary", false: "raw"}[dictionary], func(t *testing.T) {
			payload, rowGroups, err := encodeAttributeIndexRun(entries, dictionary)
			require.NoError(t, err)
			require.Equal(t, []attributeIndexRunRowGroup{{rowGroup: 2, firstEntry: 0}, {rowGroup: 3, firstEntry: 2}}, rowGroups)

			decoded, err := collectStreamAttributeIndexRun(payload, attributeIndexString, dictionary, uint64(len(entries)))
			require.NoError(t, err)
			requireAttributeIndexEntryValues(t, entries, decoded)
		})
	}
}

func TestAttributeIndexPresenceRunHasNoPayload(t *testing.T) {
	entries := []attributeIndexEntry{{key: "empty", scope: attributeIndexScopeResource, valueType: attributeIndexPresence, rowGroup: 0}}
	payload, rowGroups, err := encodeAttributeIndexRun(entries, true)
	require.NoError(t, err)
	require.Empty(t, payload.body())
	require.Len(t, rowGroups, 1)

	decoded, err := collectStreamAttributeIndexRun(payload, attributeIndexPresence, true, 1)
	require.NoError(t, err)
	require.Empty(t, decoded)
}

func TestAttributeIndexRunRejectsTruncatedSections(t *testing.T) {
	payload, _, err := encodeAttributeIndexRun([]attributeIndexEntry{{valueType: attributeIndexInt, intValue: 42}}, true)
	require.NoError(t, err)

	for i := range len(payload.dictionaryData) {
		truncated := payload
		truncated.dictionaryData = payload.dictionaryData[:i]
		_, err = collectStreamAttributeIndexRun(truncated, attributeIndexInt, true, 1)
		require.Error(t, err, "dictionary length %d", i)
	}
	for i := range len(payload.valuesData) {
		truncated := payload
		truncated.valuesData = payload.valuesData[:i]
		_, err = collectStreamAttributeIndexRun(truncated, attributeIndexInt, true, 1)
		require.Error(t, err, "values length %d", i)
	}
}

func TestAttributeIndexDictionaryRoundTripWithoutValues(t *testing.T) {
	payload, _, err := encodeAttributeIndexRun([]attributeIndexEntry{
		{valueType: attributeIndexString, stringValue: "one"},
		{valueType: attributeIndexString, stringValue: "two"},
		{valueType: attributeIndexString, stringValue: "one"},
	}, true)
	require.NoError(t, err)
	payload.valuesData = nil
	payload.valuesRawLength = 0

	var values []string
	_, err = streamAttributeIndexDictionary(payload, attributeIndexString, func(entry attributeIndexEntry) bool {
		values = append(values, strings.Clone(entry.stringValue))
		return false
	})
	require.NoError(t, err)
	require.Equal(t, []string{"one", "two"}, values)
}

func TestAttributeIndexDirectoryRoundTrip(t *testing.T) {
	directory := attributeIndexDirectory{
		Source: attributeIndexSource{
			TenantID: "tenant", BlockID: [16]byte{1, 2, 3}, DataSize: 100, FooterSize: 20,
			FooterHash: [32]byte{4, 5}, DedicatedColumnsHash: 6, WriterVersion: 1, Scopes: 0x1f,
		},
		RowGroups: 2,
		Keys: []attributeIndexKey{{
			Key: "key", GenericTypes: [attributeIndexScopeCount]uint8{1 << attributeIndexString},
			ColumnTypes: [attributeIndexScopeCount]uint8{0, 0, 1 << attributeIndexInt},
		}},
		Flushes: []attributeIndexFlush{{Scope: attributeIndexScopeSpan, FirstRowGroup: 0, LastRowGroup: 1, FirstRun: 0, RunCount: 2, Offset: 16, Length: 50}},
		Runs: []attributeIndexRun{
			{
				KeyID: 0, Scope: attributeIndexScopeSpan, ValueType: attributeIndexString, EntryCount: 2,
				Offset: 16, Length: 50, Dictionary: true,
				DictionaryLength: 20, DictionaryRawLength: 30, DictionaryChecksum: 1,
				ValuesLength: 30, ValuesRawLength: 40, ValuesChecksum: 2,
				RowGroups: []attributeIndexRunRowGroup{{rowGroup: 0, firstEntry: 0}, {rowGroup: 1, firstEntry: 1}},
			},
			{
				KeyID: 0, Scope: attributeIndexScopeSpan, ValueType: attributeIndexString, EntryCount: 100,
				Offset: 66, Length: 0, Skipped: true,
				RowGroups: []attributeIndexRunRowGroup{{rowGroup: 0, firstEntry: 0}, {rowGroup: 1, firstEntry: 50}},
			},
		},
		Stats: attributeIndexStats{Entries: 102, RunBytes: 50},
	}

	encoded := marshalAttributeIndexDirectory(&directory)
	decoded, err := unmarshalAttributeIndexDirectory(encoded)
	require.NoError(t, err)
	require.Equal(t, directory, decoded)
}

func TestAttributeIndexTrailerRoundTrip(t *testing.T) {
	var buffer bytes.Buffer
	require.NoError(t, writeAttributeIndexHeader(&buffer))
	require.NoError(t, writeAttributeIndexTrailer(&buffer, 123, 456))
	trailer, err := readAttributeIndexTrailer(buffer.Bytes())
	require.NoError(t, err)
	require.Equal(t, uint64(123), trailer.DirectoryOffset)
	require.Equal(t, uint64(456), trailer.DirectoryLength)
}

func requireAttributeIndexEntryValues(t *testing.T, expected, actual []attributeIndexEntry) {
	t.Helper()
	require.Len(t, actual, len(expected))
	for i := range expected {
		require.Equal(t, expected[i].valueType, actual[i].valueType)
		require.Equal(t, expected[i].stringValue, actual[i].stringValue)
		require.Equal(t, expected[i].intValue, actual[i].intValue)
		require.Equal(t, expected[i].doubleValue, actual[i].doubleValue)
		require.Equal(t, expected[i].boolValue, actual[i].boolValue)
	}
}
