package vparquet5

import (
	"bytes"
	"encoding/binary"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/parquet-go/parquet-go"
	"github.com/stretchr/testify/require"
)

func TestBuildAttributeIndex(t *testing.T) {
	traces := []*Trace{
		{
			TraceID: []byte{1},
			ResourceSpans: []ResourceSpans{{
				Resource: Resource{ServiceName: "one", Attrs: []Attribute{{Key: "shared", Value: []string{"a"}}}},
			}},
		},
		{
			TraceID: []byte{2},
			ResourceSpans: []ResourceSpans{{
				Resource: Resource{Attrs: []Attribute{
					{Key: "shared", ValueInt: []int64{2}},
					{Key: "second", ValueBool: []bool{true}},
				}},
			}},
		},
	}
	pf, size, footerSize := writeAttributeIndexTestParquet(t, traces)
	meta := backend.NewBlockMeta("tenant", uuid.MustParse("00000000-0000-0000-0000-000000000001"), VersionString)
	meta.Size_ = size
	meta.FooterSize = footerSize

	build := func() ([]byte, AttributeIndexBuildStats) {
		var output bytes.Buffer
		stats, err := BuildAttributeIndex(pf, meta, &output, AttributeIndexBuildOptions{FlushBudgetBytes: 1, FooterHash: [32]byte{9}})
		require.NoError(t, err)
		return output.Bytes(), stats
	}

	object, stats := build()
	require.Equal(t, uint64(len(object)), stats.SizeBytes)
	require.Equal(t, uint64(2), stats.RowGroups)
	require.Equal(t, uint64(5), stats.Entries)
	require.Equal(t, uint64(2), stats.Flushes)
	require.NotZero(t, stats.DirectoryBytes)

	trailer, err := readAttributeIndexTrailer(object)
	require.NoError(t, err)
	directory, err := unmarshalAttributeIndexDirectory(object[trailer.DirectoryOffset : trailer.DirectoryOffset+trailer.DirectoryLength])
	require.NoError(t, err)
	require.Equal(t, uint32(2), directory.RowGroups)
	require.Equal(t, [32]byte{9}, directory.Source.FooterHash)
	require.Len(t, directory.Keys, 3)
	require.Equal(t, "second", directory.Keys[0].Key)
	require.Equal(t, "service.name", directory.Keys[1].Key)
	require.Equal(t, "shared", directory.Keys[2].Key)
	require.Len(t, directory.Flushes, 2)

	var decoded []attributeIndexEntry
	for _, run := range directory.Runs {
		payload := attributeIndexRunPayload{
			dictionaryData:      object[run.Offset : run.Offset+run.DictionaryLength],
			valuesData:          object[run.Offset+run.DictionaryLength : run.Offset+run.Length],
			dictionaryRawLength: run.DictionaryRawLength,
			valuesRawLength:     run.ValuesRawLength,
		}
		require.Equal(t, attributeIndexChecksum(payload.dictionaryData), run.DictionaryChecksum)
		require.Equal(t, attributeIndexChecksum(payload.valuesData), run.ValuesChecksum)
		entries, err := collectStreamAttributeIndexRun(payload, run.ValueType, run.Dictionary, run.EntryCount)
		require.NoError(t, err)
		for i := range entries {
			entries[i].key = directory.Keys[run.KeyID].Key
			entries[i].scope = run.Scope
			entries[i].column = run.Column
		}
		decoded = append(decoded, entries...)
	}
	require.Len(t, decoded, 5)

	other, _ := build()
	require.Equal(t, object, other, "building the same rows must be deterministic")
}

func writeAttributeIndexTestParquet(t *testing.T, traces []*Trace) (*parquet.File, uint64, uint32) {
	t.Helper()
	file, err := os.CreateTemp(t.TempDir(), "data.parquet")
	require.NoError(t, err)
	writer := parquet.NewGenericWriter[Trace](file)
	for _, trace := range traces {
		_, err = writer.Write([]Trace{*trace})
		require.NoError(t, err)
		require.NoError(t, writer.Flush())
	}
	require.NoError(t, writer.Close())

	stat, err := file.Stat()
	require.NoError(t, err)
	_, err = file.Seek(-8, 2)
	require.NoError(t, err)
	var footer [8]byte
	_, err = file.Read(footer[:])
	require.NoError(t, err)
	footerSize := binary.LittleEndian.Uint32(footer[:4])
	_, err = file.Seek(0, 0)
	require.NoError(t, err)
	pf, err := parquet.OpenFile(file, stat.Size())
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, file.Close())
	})
	return pf, uint64(stat.Size()), footerSize
}
