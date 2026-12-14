package vparquet5

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"

	"github.com/golang/snappy"
)

const (
	attributeIndexFormatVersion    = 1
	attributeIndexDirectoryVersion = 1
	attributeIndexRunVersion       = 1
	attributeIndexHeaderSize       = 16
	attributeIndexTrailerSize      = 32
	attributeIndexMaxDirectorySize = 1 << 30
	attributeIndexMaxEntries       = 1 << 30
	attributeIndexMaxStringSize    = 1 << 30

	attributeIndexFeatureIterators     uint16 = 1
	attributeIndexFeatureDictRGBitsets uint16 = 2
	attributeIndexKnownFeatureFlags           = attributeIndexFeatureIterators | attributeIndexFeatureDictRGBitsets
)

var (
	attributeIndexMagic        = [8]byte{'T', 'A', 'T', 'T', 'R', 'I', 'D', 'X'}
	attributeIndexTrailerMagic = [8]byte{'T', 'A', 'T', 'T', 'R', 'E', 'N', 'D'}
)

type attributeIndexSource struct {
	TenantID             string
	BlockID              [16]byte
	DataSize             uint64
	FooterSize           uint64
	FooterHash           [32]byte
	DedicatedColumnsHash uint64
	WriterVersion        uint16
	Scopes               uint8
}

type attributeIndexKey struct {
	Key          string
	GenericTypes [attributeIndexScopeCount]uint8
	ColumnTypes  [attributeIndexScopeCount]uint8
}

type attributeIndexFlush struct {
	Scope         attributeIndexScope
	FirstRowGroup uint32
	LastRowGroup  uint32
	FirstRun      uint32
	RunCount      uint32
	Offset        uint64
	Length        uint64
}

type attributeIndexRunRowGroup struct {
	rowGroup   uint32
	firstEntry uint64
}

type attributeIndexRun struct {
	KeyID               uint32
	key                 string
	Scope               attributeIndexScope
	ValueType           attributeIndexValueType
	EntryCount          uint64
	Offset              uint64
	Length              uint64
	Dictionary          bool
	Column              bool
	Skipped             bool
	DictionaryLength    uint64
	DictionaryRawLength uint64
	DictionaryChecksum  uint32
	ValuesLength        uint64
	ValuesRawLength     uint64
	ValuesChecksum      uint32
	OwnersLength        uint64
	OwnersRawLength     uint64
	OwnersChecksum      uint32
	AttrIndexLength     uint64
	AttrIndexRawLength  uint64
	AttrIndexChecksum   uint32
	ElemIndexLength     uint64
	ElemIndexRawLength  uint64
	ElemIndexChecksum   uint32
	RowGroups           []attributeIndexRunRowGroup
}

type attributeIndexRowGroupMeta struct {
	FirstTrace        uint32
	TraceCount        uint32
	FirstOwner        [attributeIndexScopeCount]uint32
	OwnerCount        [attributeIndexScopeCount]uint32
	TopologyOffset    uint64
	TopologyLength    uint64
	TopologyRawLength uint64
	TopologyChecksum  uint32
}

type attributeIndexStats struct {
	Entries  uint64
	RunBytes uint64
}

type attributeIndexDirectory struct {
	FeatureFlags  uint16
	Source        attributeIndexSource
	RowGroups     uint32
	RowGroupMetas []attributeIndexRowGroupMeta
	Keys          []attributeIndexKey
	Flushes       []attributeIndexFlush
	Runs          []attributeIndexRun
	Stats         attributeIndexStats
}

type attributeIndexTrailer struct {
	DirectoryOffset uint64
	DirectoryLength uint64
	FeatureFlags    uint16
}

func writeAttributeIndexHeader(w io.Writer) error {
	return writeAttributeIndexHeaderWithFlags(w, 0)
}

func writeAttributeIndexHeaderWithFlags(w io.Writer, featureFlags uint16) error {
	header := make([]byte, attributeIndexHeaderSize)
	copy(header, attributeIndexMagic[:])
	binary.LittleEndian.PutUint16(header[8:], attributeIndexFormatVersion)
	binary.LittleEndian.PutUint16(header[10:], attributeIndexDirectoryVersion)
	binary.LittleEndian.PutUint16(header[12:], attributeIndexRunVersion)
	binary.LittleEndian.PutUint16(header[14:], featureFlags)
	_, err := w.Write(header)
	return err
}

func writeAttributeIndexTrailer(w io.Writer, directoryOffset, directoryLength uint64) error {
	return writeAttributeIndexTrailerWithFlags(w, directoryOffset, directoryLength, 0)
}

func writeAttributeIndexTrailerWithFlags(w io.Writer, directoryOffset, directoryLength uint64, featureFlags uint16) error {
	trailer := make([]byte, attributeIndexTrailerSize)
	binary.LittleEndian.PutUint64(trailer, directoryOffset)
	binary.LittleEndian.PutUint64(trailer[8:], directoryLength)
	binary.LittleEndian.PutUint16(trailer[16:], attributeIndexFormatVersion)
	binary.LittleEndian.PutUint16(trailer[18:], attributeIndexDirectoryVersion)
	binary.LittleEndian.PutUint16(trailer[20:], attributeIndexRunVersion)
	binary.LittleEndian.PutUint16(trailer[22:], featureFlags)
	copy(trailer[24:], attributeIndexTrailerMagic[:])
	_, err := w.Write(trailer)
	return err
}

func readAttributeIndexTrailer(object []byte) (attributeIndexTrailer, error) {
	if len(object) < attributeIndexTrailerSize {
		return attributeIndexTrailer{}, io.ErrUnexpectedEOF
	}
	return parseAttributeIndexTrailer(object[len(object)-attributeIndexTrailerSize:])
}

func parseAttributeIndexTrailer(data []byte) (attributeIndexTrailer, error) {
	var trailer attributeIndexTrailer
	if len(data) != attributeIndexTrailerSize {
		return trailer, io.ErrUnexpectedEOF
	}
	if !bytes.Equal(data[24:], attributeIndexTrailerMagic[:]) {
		return trailer, errors.New("invalid attribute index trailer magic")
	}
	if binary.LittleEndian.Uint16(data[16:]) != attributeIndexFormatVersion ||
		binary.LittleEndian.Uint16(data[18:]) != attributeIndexDirectoryVersion ||
		binary.LittleEndian.Uint16(data[20:]) != attributeIndexRunVersion {
		return trailer, errors.New("unsupported attribute index version")
	}
	featureFlags := binary.LittleEndian.Uint16(data[22:])
	if featureFlags&^attributeIndexKnownFeatureFlags != 0 {
		return trailer, errors.New("unsupported attribute index feature flags")
	}
	trailer.FeatureFlags = featureFlags
	trailer.DirectoryOffset = binary.LittleEndian.Uint64(data)
	trailer.DirectoryLength = binary.LittleEndian.Uint64(data[8:])
	if trailer.DirectoryLength > attributeIndexMaxDirectorySize {
		return trailer, errors.New("attribute index directory exceeds size limit")
	}
	return trailer, nil
}

type attributeIndexEncoder struct {
	bytes.Buffer
}

func (e *attributeIndexEncoder) uint8(value uint8) {
	_ = e.WriteByte(value)
}

func (e *attributeIndexEncoder) uint16(value uint16) {
	var data [2]byte
	binary.LittleEndian.PutUint16(data[:], value)
	_, _ = e.Write(data[:])
}

func (e *attributeIndexEncoder) uint32(value uint32) {
	var data [4]byte
	binary.LittleEndian.PutUint32(data[:], value)
	_, _ = e.Write(data[:])
}

func (e *attributeIndexEncoder) uint64(value uint64) {
	var data [8]byte
	binary.LittleEndian.PutUint64(data[:], value)
	_, _ = e.Write(data[:])
}

func (e *attributeIndexEncoder) uvarint(value uint64) {
	var data [binary.MaxVarintLen64]byte
	n := binary.PutUvarint(data[:], value)
	_, _ = e.Write(data[:n])
}

func (e *attributeIndexEncoder) varint(value int64) {
	var data [binary.MaxVarintLen64]byte
	n := binary.PutVarint(data[:], value)
	_, _ = e.Write(data[:n])
}

func (e *attributeIndexEncoder) string(value string) {
	e.uvarint(uint64(len(value)))
	_, _ = e.WriteString(value)
}

type attributeIndexDecoder struct {
	data   []byte
	offset int
}

func (d *attributeIndexDecoder) remaining() int {
	return len(d.data) - d.offset
}

func (d *attributeIndexDecoder) take(length int) ([]byte, error) {
	if length < 0 || length > d.remaining() {
		return nil, io.ErrUnexpectedEOF
	}
	value := d.data[d.offset : d.offset+length]
	d.offset += length
	return value, nil
}

func (d *attributeIndexDecoder) uint8() (uint8, error) {
	data, err := d.take(1)
	if err != nil {
		return 0, err
	}
	return data[0], nil
}

func (d *attributeIndexDecoder) uint16() (uint16, error) {
	data, err := d.take(2)
	if err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint16(data), nil
}

func (d *attributeIndexDecoder) uint32() (uint32, error) {
	data, err := d.take(4)
	if err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint32(data), nil
}

func (d *attributeIndexDecoder) uint64() (uint64, error) {
	data, err := d.take(8)
	if err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint64(data), nil
}

func (d *attributeIndexDecoder) uvarint() (uint64, error) {
	value, n := binary.Uvarint(d.data[d.offset:])
	if n == 0 {
		return 0, io.ErrUnexpectedEOF
	}
	if n < 0 {
		return 0, errors.New("attribute index varint overflows uint64")
	}
	d.offset += n
	return value, nil
}

func (d *attributeIndexDecoder) varint() (int64, error) {
	value, n := binary.Varint(d.data[d.offset:])
	if n == 0 {
		return 0, io.ErrUnexpectedEOF
	}
	if n < 0 {
		return 0, errors.New("attribute index varint overflows int64")
	}
	d.offset += n
	return value, nil
}

func (d *attributeIndexDecoder) bytes() ([]byte, error) {
	length, err := d.uvarint()
	if err != nil {
		return nil, err
	}
	if length > uint64(d.remaining()) {
		return nil, io.ErrUnexpectedEOF
	}
	return d.take(int(length))
}

func (d *attributeIndexDecoder) string() (string, error) {
	length, err := d.uvarint()
	if err != nil {
		return "", err
	}
	if length > attributeIndexMaxStringSize {
		return "", errors.New("attribute index string exceeds size limit")
	}
	data, err := d.take(int(length))
	return string(data), err
}

func (d *attributeIndexDecoder) count(limit uint64) (int, error) {
	count, err := d.uvarint()
	if err != nil {
		return 0, err
	}
	if count > limit || count > uint64(d.remaining()+1) {
		return 0, errors.New("invalid attribute index count")
	}
	return int(count), nil
}

func marshalAttributeIndexDirectory(directory *attributeIndexDirectory) []byte {
	var e attributeIndexEncoder
	hasIterators := directory.FeatureFlags&attributeIndexFeatureIterators != 0
	e.uint16(attributeIndexDirectoryVersion)
	e.uint16(directory.FeatureFlags)
	e.string(directory.Source.TenantID)
	_, _ = e.Write(directory.Source.BlockID[:])
	e.uint64(directory.Source.DataSize)
	e.uint64(directory.Source.FooterSize)
	_, _ = e.Write(directory.Source.FooterHash[:])
	e.uint64(directory.Source.DedicatedColumnsHash)
	e.uint16(directory.Source.WriterVersion)
	e.uint8(directory.Source.Scopes)
	e.uint8(0)
	e.uvarint(uint64(directory.RowGroups))
	if hasIterators {
		e.uvarint(uint64(len(directory.RowGroupMetas)))
		for i := range directory.RowGroupMetas {
			rg := &directory.RowGroupMetas[i]
			e.uvarint(uint64(rg.FirstTrace))
			e.uvarint(uint64(rg.TraceCount))
			for scope := range attributeIndexScopeCount {
				e.uvarint(uint64(rg.FirstOwner[scope]))
				e.uvarint(uint64(rg.OwnerCount[scope]))
			}
			e.uint64(rg.TopologyOffset)
			e.uint64(rg.TopologyLength)
			e.uint64(rg.TopologyRawLength)
			e.uint32(rg.TopologyChecksum)
		}
	}
	e.uvarint(uint64(len(directory.Keys)))
	for i := range directory.Keys {
		key := &directory.Keys[i]
		e.string(key.Key)
		for scope := range attributeIndexScopeCount {
			e.uint8(key.GenericTypes[scope])
			e.uint8(key.ColumnTypes[scope])
		}
	}

	e.uvarint(uint64(len(directory.Flushes)))
	for i := range directory.Flushes {
		flush := &directory.Flushes[i]
		e.uint8(uint8(flush.Scope))
		e.uvarint(uint64(flush.FirstRowGroup))
		e.uvarint(uint64(flush.LastRowGroup))
		e.uvarint(uint64(flush.FirstRun))
		e.uvarint(uint64(flush.RunCount))
		e.uint64(flush.Offset)
		e.uint64(flush.Length)
	}

	e.uvarint(uint64(len(directory.Runs)))
	for i := range directory.Runs {
		run := &directory.Runs[i]
		e.uvarint(uint64(run.KeyID))
		e.uint8(uint8(run.Scope))
		e.uint8(uint8(run.ValueType))
		var flags uint8
		if run.Dictionary {
			flags |= 1
		}
		if run.Column {
			flags |= 2
		}
		if run.Skipped {
			flags |= 4
		}
		e.uint8(flags)
		e.uvarint(run.EntryCount)
		e.uint64(run.Offset)
		e.uint64(run.Length)
		e.uint64(run.DictionaryLength)
		e.uint64(run.DictionaryRawLength)
		e.uint32(run.DictionaryChecksum)
		e.uint64(run.ValuesLength)
		e.uint64(run.ValuesRawLength)
		e.uint32(run.ValuesChecksum)
		if hasIterators {
			e.uint64(run.OwnersLength)
			e.uint64(run.OwnersRawLength)
			e.uint32(run.OwnersChecksum)
			e.uint64(run.AttrIndexLength)
			e.uint64(run.AttrIndexRawLength)
			e.uint32(run.AttrIndexChecksum)
			e.uint64(run.ElemIndexLength)
			e.uint64(run.ElemIndexRawLength)
			e.uint32(run.ElemIndexChecksum)
		}
		e.uvarint(uint64(len(run.RowGroups)))
		for _, rowGroup := range run.RowGroups {
			e.uvarint(uint64(rowGroup.rowGroup))
			e.uvarint(rowGroup.firstEntry)
		}
	}
	e.uint64(directory.Stats.Entries)
	e.uint64(directory.Stats.RunBytes)
	return e.Bytes()
}

func unmarshalAttributeIndexDirectory(data []byte) (attributeIndexDirectory, error) {
	var directory attributeIndexDirectory
	if len(data) > attributeIndexMaxDirectorySize {
		return directory, errors.New("attribute index directory exceeds size limit")
	}
	d := attributeIndexDecoder{data: data}
	version, err := d.uint16()
	if err != nil {
		return directory, err
	}
	if version != attributeIndexDirectoryVersion {
		return directory, fmt.Errorf("unsupported attribute index directory version %d", version)
	}
	flags, err := d.uint16()
	if err != nil {
		return directory, err
	}
	if flags&^attributeIndexKnownFeatureFlags != 0 {
		return directory, errors.New("unsupported attribute index directory flags")
	}
	directory.FeatureFlags = flags
	hasIterators := flags&attributeIndexFeatureIterators != 0
	if directory.Source.TenantID, err = d.string(); err != nil {
		return directory, err
	}
	blockID, err := d.take(16)
	if err != nil {
		return directory, err
	}
	copy(directory.Source.BlockID[:], blockID)
	if directory.Source.DataSize, err = d.uint64(); err != nil {
		return directory, err
	}
	if directory.Source.FooterSize, err = d.uint64(); err != nil {
		return directory, err
	}
	footerHash, err := d.take(32)
	if err != nil {
		return directory, err
	}
	copy(directory.Source.FooterHash[:], footerHash)
	if directory.Source.DedicatedColumnsHash, err = d.uint64(); err != nil {
		return directory, err
	}
	if directory.Source.WriterVersion, err = d.uint16(); err != nil {
		return directory, err
	}
	if directory.Source.Scopes, err = d.uint8(); err != nil {
		return directory, err
	}
	reserved, err := d.uint8()
	if err != nil {
		return directory, err
	}
	if reserved != 0 {
		return directory, errors.New("invalid attribute index directory reserved bits")
	}
	rowGroups, err := d.uvarint()
	if err != nil {
		return directory, err
	}
	if rowGroups > math.MaxUint32 {
		return directory, errors.New("too many attribute index row groups")
	}
	directory.RowGroups = uint32(rowGroups)

	if hasIterators {
		rgMetaCount, err := d.count(uint64(directory.RowGroups))
		if err != nil {
			return directory, err
		}
		directory.RowGroupMetas = make([]attributeIndexRowGroupMeta, rgMetaCount)
		for i := range directory.RowGroupMetas {
			rg := &directory.RowGroupMetas[i]
			firstTrace, err := d.uvarint()
			if err != nil {
				return directory, err
			}
			traceCount, err := d.uvarint()
			if err != nil {
				return directory, err
			}
			if firstTrace > math.MaxUint32 || traceCount > math.MaxUint32 {
				return directory, errors.New("attribute index row group trace count overflows uint32")
			}
			rg.FirstTrace = uint32(firstTrace)
			rg.TraceCount = uint32(traceCount)
			for scope := range attributeIndexScopeCount {
				firstOwner, err := d.uvarint()
				if err != nil {
					return directory, err
				}
				ownerCount, err := d.uvarint()
				if err != nil {
					return directory, err
				}
				if firstOwner > math.MaxUint32 || ownerCount > math.MaxUint32 {
					return directory, errors.New("attribute index row group owner count overflows uint32")
				}
				rg.FirstOwner[scope] = uint32(firstOwner)
				rg.OwnerCount[scope] = uint32(ownerCount)
			}
			if rg.TopologyOffset, err = d.uint64(); err != nil {
				return directory, err
			}
			if rg.TopologyLength, err = d.uint64(); err != nil {
				return directory, err
			}
			if rg.TopologyRawLength, err = d.uint64(); err != nil {
				return directory, err
			}
			if rg.TopologyChecksum, err = d.uint32(); err != nil {
				return directory, err
			}
		}
	}

	keyCount, err := d.count(attributeIndexMaxEntries)
	if err != nil {
		return directory, err
	}
	directory.Keys = make([]attributeIndexKey, keyCount)
	for i := range directory.Keys {
		key := &directory.Keys[i]
		if key.Key, err = d.string(); err != nil {
			return directory, err
		}
		for scope := range attributeIndexScopeCount {
			if key.GenericTypes[scope], err = d.uint8(); err != nil {
				return directory, err
			}
			if key.ColumnTypes[scope], err = d.uint8(); err != nil {
				return directory, err
			}
		}
	}

	flushCount, err := d.count(attributeIndexMaxEntries)
	if err != nil {
		return directory, err
	}
	directory.Flushes = make([]attributeIndexFlush, flushCount)
	for i := range directory.Flushes {
		flush := &directory.Flushes[i]
		scope, err := d.uint8()
		if err != nil {
			return directory, err
		}
		flush.Scope = attributeIndexScope(scope)
		firstRowGroup, err := d.uvarint()
		if err != nil {
			return directory, err
		}
		lastRowGroup, err := d.uvarint()
		if err != nil {
			return directory, err
		}
		firstRun, err := d.uvarint()
		if err != nil {
			return directory, err
		}
		runCount, err := d.uvarint()
		if err != nil {
			return directory, err
		}
		if firstRowGroup > math.MaxUint32 || lastRowGroup > math.MaxUint32 || firstRun > math.MaxUint32 || runCount > math.MaxUint32 {
			return directory, errors.New("attribute index flush count overflows uint32")
		}
		flush.FirstRowGroup = uint32(firstRowGroup)
		flush.LastRowGroup = uint32(lastRowGroup)
		flush.FirstRun = uint32(firstRun)
		flush.RunCount = uint32(runCount)
		if flush.Offset, err = d.uint64(); err != nil {
			return directory, err
		}
		if flush.Length, err = d.uint64(); err != nil {
			return directory, err
		}
	}

	runCount, err := d.count(attributeIndexMaxEntries)
	if err != nil {
		return directory, err
	}
	directory.Runs = make([]attributeIndexRun, runCount)
	for i := range directory.Runs {
		run := &directory.Runs[i]
		keyID, err := d.uvarint()
		if err != nil {
			return directory, err
		}
		if keyID > math.MaxUint32 {
			return directory, errors.New("attribute index key ID overflows uint32")
		}
		run.KeyID = uint32(keyID)
		scope, err := d.uint8()
		if err != nil {
			return directory, err
		}
		run.Scope = attributeIndexScope(scope)
		valueType, err := d.uint8()
		if err != nil {
			return directory, err
		}
		run.ValueType = attributeIndexValueType(valueType)
		flags, err := d.uint8()
		if err != nil {
			return directory, err
		}
		if flags&^7 != 0 {
			return directory, errors.New("unsupported attribute index run flags")
		}
		run.Dictionary = flags&1 != 0
		run.Column = flags&2 != 0
		run.Skipped = flags&4 != 0
		if run.EntryCount, err = d.uvarint(); err != nil {
			return directory, err
		}
		if run.EntryCount > attributeIndexMaxEntries {
			return directory, errors.New("attribute index run exceeds entry limit")
		}
		if run.Offset, err = d.uint64(); err != nil {
			return directory, err
		}
		if run.Length, err = d.uint64(); err != nil {
			return directory, err
		}
		if run.DictionaryLength, err = d.uint64(); err != nil {
			return directory, err
		}
		if run.DictionaryRawLength, err = d.uint64(); err != nil {
			return directory, err
		}
		if run.DictionaryChecksum, err = d.uint32(); err != nil {
			return directory, err
		}
		if run.ValuesLength, err = d.uint64(); err != nil {
			return directory, err
		}
		if run.ValuesRawLength, err = d.uint64(); err != nil {
			return directory, err
		}
		if run.ValuesChecksum, err = d.uint32(); err != nil {
			return directory, err
		}
		if hasIterators {
			if run.OwnersLength, err = d.uint64(); err != nil {
				return directory, err
			}
			if run.OwnersRawLength, err = d.uint64(); err != nil {
				return directory, err
			}
			if run.OwnersChecksum, err = d.uint32(); err != nil {
				return directory, err
			}
			if run.AttrIndexLength, err = d.uint64(); err != nil {
				return directory, err
			}
			if run.AttrIndexRawLength, err = d.uint64(); err != nil {
				return directory, err
			}
			if run.AttrIndexChecksum, err = d.uint32(); err != nil {
				return directory, err
			}
			if run.ElemIndexLength, err = d.uint64(); err != nil {
				return directory, err
			}
			if run.ElemIndexRawLength, err = d.uint64(); err != nil {
				return directory, err
			}
			if run.ElemIndexChecksum, err = d.uint32(); err != nil {
				return directory, err
			}
		}
		rowGroupCount, err := d.count(uint64(directory.RowGroups))
		if err != nil {
			return directory, err
		}
		run.RowGroups = make([]attributeIndexRunRowGroup, rowGroupCount)
		for j := range run.RowGroups {
			rowGroup, err := d.uvarint()
			if err != nil {
				return directory, err
			}
			if rowGroup > math.MaxUint32 {
				return directory, errors.New("attribute index row group overflows uint32")
			}
			run.RowGroups[j].rowGroup = uint32(rowGroup)
			if run.RowGroups[j].firstEntry, err = d.uvarint(); err != nil {
				return directory, err
			}
		}
	}
	if directory.Stats.Entries, err = d.uint64(); err != nil {
		return directory, err
	}
	if directory.Stats.RunBytes, err = d.uint64(); err != nil {
		return directory, err
	}
	if d.remaining() != 0 {
		return directory, errors.New("trailing data in attribute index directory")
	}
	return directory, nil
}

type attributeIndexRunPayload struct {
	dictionaryData      []byte
	valuesData          []byte
	dictionaryRawLength uint64
	valuesRawLength     uint64
}

func (p attributeIndexRunPayload) body() []byte {
	body := make([]byte, 0, len(p.dictionaryData)+len(p.valuesData))
	body = append(body, p.dictionaryData...)
	body = append(body, p.valuesData...)
	return body
}

func encodeAttributeIndexRun(entries []attributeIndexEntry, dictionary bool) (attributeIndexRunPayload, []attributeIndexRunRowGroup, error) {
	if len(entries) == 0 {
		return attributeIndexRunPayload{}, nil, errors.New("cannot encode empty attribute index run")
	}
	valueType := entries[0].valueType
	rowGroups := make([]attributeIndexRunRowGroup, 0, 1)
	previousRowGroup := entries[0].rowGroup
	for i := range entries {
		entry := &entries[i]
		if entry.valueType != valueType {
			return attributeIndexRunPayload{}, nil, errors.New("attribute index run contains multiple value types")
		}
		if entry.rowGroup < previousRowGroup {
			return attributeIndexRunPayload{}, nil, errors.New("attribute index run row groups are not sorted")
		}
		previousRowGroup = entry.rowGroup
		if len(rowGroups) == 0 || rowGroups[len(rowGroups)-1].rowGroup != entry.rowGroup {
			rowGroups = append(rowGroups, attributeIndexRunRowGroup{rowGroup: entry.rowGroup, firstEntry: uint64(i)})
		}
	}

	var payload attributeIndexRunPayload
	if valueType != attributeIndexPresence {
		var values attributeIndexEncoder
		if dictionary {
			var dictionaryValues attributeIndexEncoder
			codes, err := encodeAttributeIndexDictionary(&dictionaryValues, entries, valueType)
			if err != nil {
				return attributeIndexRunPayload{}, nil, err
			}
			dictionarySize := 0
			for _, code := range codes {
				values.uvarint(code)
				dictionarySize = max(dictionarySize, int(code)+1)
			}
			var rawDictionary attributeIndexEncoder
			rawDictionary.uvarint(uint64(dictionarySize))
			_, _ = rawDictionary.Write(dictionaryValues.Bytes())
			payload.dictionaryRawLength = uint64(rawDictionary.Len())
			payload.dictionaryData = snappy.Encode(nil, rawDictionary.Bytes())
		} else {
			if err := encodeAttributeIndexRawValues(&values, entries, valueType); err != nil {
				return attributeIndexRunPayload{}, nil, err
			}
		}
		payload.valuesRawLength = uint64(values.Len())
		payload.valuesData = snappy.Encode(nil, values.Bytes())
	}
	return payload, rowGroups, nil
}

func encodeAttributeIndexDictionary(output *attributeIndexEncoder, entries []attributeIndexEntry, valueType attributeIndexValueType) ([]uint64, error) {
	codes := make([]uint64, len(entries))
	switch valueType {
	case attributeIndexString:
		positions := make(map[string]uint64)
		for i := range entries {
			value := entries[i].stringValue
			position, ok := positions[value]
			if !ok {
				position = uint64(len(positions))
				positions[value] = position
				output.string(value)
			}
			codes[i] = position
		}
	case attributeIndexInt:
		positions := make(map[int64]uint64)
		for i := range entries {
			value := entries[i].intValue
			position, ok := positions[value]
			if !ok {
				position = uint64(len(positions))
				positions[value] = position
				output.varint(value)
			}
			codes[i] = position
		}
	case attributeIndexDouble:
		positions := make(map[uint64]uint64)
		for i := range entries {
			value := math.Float64bits(entries[i].doubleValue)
			position, ok := positions[value]
			if !ok {
				position = uint64(len(positions))
				positions[value] = position
				output.uint64(value)
			}
			codes[i] = position
		}
	case attributeIndexBool:
		positions := make(map[bool]uint64)
		for i := range entries {
			value := entries[i].boolValue
			position, ok := positions[value]
			if !ok {
				position = uint64(len(positions))
				positions[value] = position
				if value {
					output.uint8(1)
				} else {
					output.uint8(0)
				}
			}
			codes[i] = position
		}
	default:
		return nil, fmt.Errorf("cannot dictionary-encode attribute index value type %d", valueType)
	}
	return codes, nil
}

func encodeAttributeIndexRawValues(output *attributeIndexEncoder, entries []attributeIndexEntry, valueType attributeIndexValueType) error {
	for i := range entries {
		entry := &entries[i]
		switch valueType {
		case attributeIndexString:
			output.string(entry.stringValue)
		case attributeIndexInt:
			output.varint(entry.intValue)
		case attributeIndexDouble:
			output.uint64(math.Float64bits(entry.doubleValue))
		case attributeIndexBool:
			if entry.boolValue {
				output.uint8(1)
			} else {
				output.uint8(0)
			}
		case attributeIndexPresence:
		default:
			return fmt.Errorf("unknown attribute index value type %d", valueType)
		}
	}
	return nil
}

func decodeAttributeIndexRun(payload attributeIndexRunPayload, valueType attributeIndexValueType, dictionary bool, entryCount uint64) ([]attributeIndexEntry, error) {
	if entryCount == 0 || entryCount > attributeIndexMaxEntries {
		return nil, errors.New("invalid attribute index run entry count")
	}
	dictionaryData, err := decodeAttributeIndexSection(payload.dictionaryData, payload.dictionaryRawLength)
	if err != nil {
		return nil, fmt.Errorf("decoding attribute index dictionary: %w", err)
	}
	valuesData, err := decodeAttributeIndexSection(payload.valuesData, payload.valuesRawLength)
	if err != nil {
		return nil, fmt.Errorf("decoding attribute index values: %w", err)
	}

	entries := make([]attributeIndexEntry, int(entryCount))
	if valueType == attributeIndexPresence {
		if len(dictionaryData) != 0 || len(valuesData) != 0 {
			return nil, errors.New("presence run contains a value payload")
		}
		for i := range entries {
			entries[i].valueType = attributeIndexPresence
		}
		return entries, nil
	}

	var dictionaryEntries []attributeIndexEntry
	if dictionary {
		dictionaryEntries, err = decodeAttributeIndexDictionaryData(dictionaryData, valueType, entryCount)
		if err != nil {
			return nil, err
		}
	} else if len(dictionaryData) != 0 {
		return nil, errors.New("raw attribute index run contains a dictionary")
	}

	values := attributeIndexDecoder{data: valuesData}
	for i := range entries {
		entries[i].valueType = valueType
		if dictionary {
			code, err := values.uvarint()
			if err != nil {
				return nil, err
			}
			if code >= uint64(len(dictionaryEntries)) {
				return nil, errors.New("attribute index dictionary code out of bounds")
			}
			copyAttributeIndexValue(&entries[i], dictionaryEntries[code])
		} else if err := decodeAttributeIndexValue(&values, &entries[i], valueType); err != nil {
			return nil, err
		}
	}
	if values.remaining() != 0 {
		return nil, errors.New("trailing data in attribute index values section")
	}
	return entries, nil
}

func decodeAttributeIndexRunDictionary(payload attributeIndexRunPayload, valueType attributeIndexValueType) ([]attributeIndexEntry, error) {
	data, err := decodeAttributeIndexSection(payload.dictionaryData, payload.dictionaryRawLength)
	if err != nil {
		return nil, fmt.Errorf("decoding attribute index dictionary: %w", err)
	}
	return decodeAttributeIndexDictionaryData(data, valueType, attributeIndexMaxEntries)
}

func decodeAttributeIndexDictionaryData(data []byte, valueType attributeIndexValueType, maxEntries uint64) ([]attributeIndexEntry, error) {
	dictionary := attributeIndexDecoder{data: data}
	count, err := dictionary.uvarint()
	if err != nil {
		return nil, err
	}
	if count == 0 || count > maxEntries || count > attributeIndexMaxEntries || count > uint64(dictionary.remaining()+1) {
		return nil, errors.New("invalid attribute index dictionary count")
	}
	entries := make([]attributeIndexEntry, int(count))
	for position := range entries {
		if err := decodeAttributeIndexValue(&dictionary, &entries[position], valueType); err != nil {
			return nil, err
		}
	}
	if dictionary.remaining() != 0 {
		return nil, errors.New("trailing data in attribute index dictionary")
	}
	return entries, nil
}

func decodeAttributeIndexSection(data []byte, rawLength uint64) ([]byte, error) {
	if rawLength == 0 {
		if len(data) != 0 {
			return nil, errors.New("compressed section is not empty")
		}
		return nil, nil
	}
	if rawLength > attributeIndexMaxStringSize {
		return nil, errors.New("attribute index section exceeds size limit")
	}
	decodedLength, err := snappy.DecodedLen(data)
	if err != nil {
		return nil, err
	}
	if decodedLength != int(rawLength) {
		return nil, errors.New("attribute index section length mismatch")
	}
	decoded, err := snappy.Decode(nil, data)
	if err != nil {
		return nil, err
	}
	if len(decoded) != int(rawLength) {
		return nil, errors.New("attribute index decoded section length mismatch")
	}
	return decoded, nil
}

func decodeAttributeIndexValue(d *attributeIndexDecoder, entry *attributeIndexEntry, valueType attributeIndexValueType) error {
	entry.valueType = valueType
	switch valueType {
	case attributeIndexString:
		value, err := d.string()
		entry.stringValue = value
		return err
	case attributeIndexInt:
		value, err := d.varint()
		entry.intValue = value
		return err
	case attributeIndexDouble:
		value, err := d.uint64()
		entry.doubleValue = math.Float64frombits(value)
		return err
	case attributeIndexBool:
		value, err := d.uint8()
		if err != nil {
			return err
		}
		if value > 1 {
			return errors.New("invalid attribute index boolean")
		}
		entry.boolValue = value == 1
		return nil
	case attributeIndexPresence:
		return nil
	default:
		return fmt.Errorf("unknown attribute index value type %d", valueType)
	}
}

func copyAttributeIndexValue(destination *attributeIndexEntry, source attributeIndexEntry) {
	destination.stringValue = source.stringValue
	destination.intValue = source.intValue
	destination.doubleValue = source.doubleValue
	destination.boolValue = source.boolValue
}

func attributeIndexChecksum(data []byte) uint32 {
	return crc32.ChecksumIEEE(data)
}

// attributeIndexRunBitsetBytes returns the number of bytes per dictionary entry for
// per-value row-group bitsets covering [firstRG, lastRG]. Single-RG runs need 0 bytes.
func attributeIndexRunBitsetBytes(rowGroups []attributeIndexRunRowGroup) int {
	if len(rowGroups) <= 1 {
		return 0
	}
	firstRG := rowGroups[0].rowGroup
	lastRG := rowGroups[len(rowGroups)-1].rowGroup
	if lastRG <= firstRG {
		return 0
	}
	return int((lastRG-firstRG)/8) + 1
}

// attributeIndexJobRGMask builds a byte bitmask aligned to run.RowGroups[0].rowGroup
// for the row groups in job. Returns nil when bitsetBytes == 0.
func attributeIndexJobRGMask(run *attributeIndexRun, job attributeIndexJob, bitsetBytes int) []byte {
	if bitsetBytes == 0 || len(run.RowGroups) == 0 {
		return nil
	}
	firstRG := run.RowGroups[0].rowGroup
	lastRG := run.RowGroups[len(run.RowGroups)-1].rowGroup
	lo := max(firstRG, job.firstRowGroup)
	hi := min(lastRG+1, job.endRowGroup)
	mask := make([]byte, bitsetBytes)
	for rg := lo; rg < hi; rg++ {
		rel := rg - firstRG
		mask[rel/8] |= 1 << (rel % 8)
	}
	return mask
}

func byteBitsetIntersects(a, b []byte) bool {
	for i := range min(len(a), len(b)) {
		if a[i]&b[i] != 0 {
			return true
		}
	}
	return false
}
