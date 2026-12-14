package vparquet5

import (
	"errors"
	"fmt"
)

// streamAttributeIndexRun emits values in [start, end) without allocating an entry slice.
func streamAttributeIndexRun(payload attributeIndexRunPayload, valueType attributeIndexValueType, dictionary bool, entryCount, start, end uint64, callback func(attributeIndexEntry) bool) (bool, error) {
	return streamAttributeIndexRunWithBitsets(payload, valueType, dictionary, 0, entryCount, start, end, callback)
}

func streamAttributeIndexRunWithBitsets(payload attributeIndexRunPayload, valueType attributeIndexValueType, dictionary bool, bitsetBytes int, entryCount, start, end uint64, callback func(attributeIndexEntry) bool) (bool, error) {
	if entryCount == 0 || entryCount > attributeIndexMaxEntries || start > end || end > entryCount {
		return false, errors.New("invalid attribute index value range")
	}
	if valueType == attributeIndexPresence || start == end {
		return false, nil
	}

	var dictionaryValues *attributeIndexTypedDictionary
	if dictionary {
		data, err := decodeAttributeIndexSection(payload.dictionaryData, payload.dictionaryRawLength)
		if err != nil {
			return false, fmt.Errorf("decoding attribute index dictionary: %w", err)
		}
		dictionaryValues, err = decodeAttributeIndexTypedDictionaryWithBitsets(data, valueType, entryCount, bitsetBytes)
		if err != nil {
			return false, err
		}
	} else if payload.dictionaryRawLength != 0 {
		return false, errors.New("raw attribute index run contains a dictionary")
	}
	valuesData, err := decodeAttributeIndexSection(payload.valuesData, payload.valuesRawLength)
	if err != nil {
		return false, fmt.Errorf("decoding attribute index values: %w", err)
	}
	values := attributeIndexDecoder{data: valuesData}

	for position := uint64(0); position < entryCount; position++ {
		var entry attributeIndexEntry
		entry.valueType = valueType
		if dictionary {
			code, err := values.uvarint()
			if err != nil {
				return false, err
			}
			if err := dictionaryValues.value(code, &entry); err != nil {
				return false, err
			}
		} else if err := decodeAttributeIndexStreamValue(&values, &entry, valueType); err != nil {
			return false, err
		}
		if position >= start && callback(entry) {
			return true, nil
		}
		if position+1 == end {
			if end == entryCount && values.remaining() != 0 {
				return false, errors.New("trailing data in attribute index values section")
			}
			return false, nil
		}
	}
	if values.remaining() != 0 {
		return false, errors.New("trailing data in attribute index values section")
	}
	return false, nil
}

// streamAttributeIndexDictionary emits a dictionary without reading or allocating value codes.
func streamAttributeIndexDictionary(payload attributeIndexRunPayload, valueType attributeIndexValueType, callback func(attributeIndexEntry) bool) (bool, error) {
	return streamAttributeIndexDictionaryWithBitsets(payload, valueType, 0, nil, callback)
}

// streamAttributeIndexDictionaryWithBitsets emits dictionary values, optionally filtering
// entries to those whose per-value row-group bitset intersects jobMask.
func streamAttributeIndexDictionaryWithBitsets(payload attributeIndexRunPayload, valueType attributeIndexValueType, bitsetBytes int, jobMask []byte, callback func(attributeIndexEntry) bool) (bool, error) {
	data, err := decodeAttributeIndexSection(payload.dictionaryData, payload.dictionaryRawLength)
	if err != nil {
		return false, fmt.Errorf("decoding attribute index dictionary: %w", err)
	}
	dictionary := attributeIndexDecoder{data: data}
	count, err := dictionary.uvarint()
	if err != nil {
		return false, err
	}
	if count == 0 || count > attributeIndexMaxEntries || count > uint64(dictionary.remaining()+1) {
		return false, errors.New("invalid attribute index dictionary count")
	}
	var bitsets []byte
	if bitsetBytes > 0 {
		totalBitsetBytes := int(count) * bitsetBytes
		if totalBitsetBytes < 0 || totalBitsetBytes > dictionary.remaining() {
			return false, errors.New("attribute index dictionary bitsets exceed section size")
		}
		bitsets = data[len(data)-totalBitsetBytes:]
		dictionary.data = data[:len(data)-totalBitsetBytes]
	}
	for idx := range int(count) {
		var entry attributeIndexEntry
		if err := decodeAttributeIndexStreamValue(&dictionary, &entry, valueType); err != nil {
			return false, err
		}
		if len(jobMask) > 0 && len(bitsets) > 0 {
			entryBits := bitsets[idx*bitsetBytes : (idx+1)*bitsetBytes]
			if !byteBitsetIntersects(entryBits, jobMask) {
				continue
			}
		}
		if callback(entry) {
			return true, nil
		}
	}
	if dictionary.remaining() != 0 {
		return false, errors.New("trailing data in attribute index dictionary")
	}
	return false, nil
}

func decodeAttributeIndexStreamValue(decoder *attributeIndexDecoder, entry *attributeIndexEntry, valueType attributeIndexValueType) error {
	if valueType != attributeIndexString {
		return decodeAttributeIndexValue(decoder, entry, valueType)
	}
	data, err := decoder.bytes()
	if err != nil {
		return err
	}
	entry.valueType = attributeIndexString
	entry.stringValue = unsafeToString(data)
	return nil
}

type attributeIndexTypedDictionary struct {
	strings []string
	ints    []int64
	doubles []float64
	bools   []bool
}

func decodeAttributeIndexTypedDictionary(data []byte, valueType attributeIndexValueType, maxEntries uint64) (*attributeIndexTypedDictionary, error) {
	return decodeAttributeIndexTypedDictionaryWithBitsets(data, valueType, maxEntries, 0)
}

func decodeAttributeIndexTypedDictionaryWithBitsets(data []byte, valueType attributeIndexValueType, maxEntries uint64, bitsetBytes int) (*attributeIndexTypedDictionary, error) {
	decoder := attributeIndexDecoder{data: data}
	count, err := decoder.uvarint()
	if err != nil {
		return nil, err
	}
	if count == 0 || count > maxEntries || count > attributeIndexMaxEntries || count > uint64(decoder.remaining()+1) {
		return nil, errors.New("invalid attribute index dictionary count")
	}
	if bitsetBytes > 0 {
		totalBitsetBytes := int(count) * bitsetBytes
		if totalBitsetBytes < 0 || totalBitsetBytes > decoder.remaining() {
			return nil, errors.New("attribute index dictionary bitsets exceed section size")
		}
		decoder.data = data[:len(data)-totalBitsetBytes]
	}

	dictionary := &attributeIndexTypedDictionary{}
	switch valueType {
	case attributeIndexString:
		dictionary.strings = make([]string, int(count))
	case attributeIndexInt:
		dictionary.ints = make([]int64, int(count))
	case attributeIndexDouble:
		dictionary.doubles = make([]float64, int(count))
	case attributeIndexBool:
		dictionary.bools = make([]bool, int(count))
	default:
		return nil, fmt.Errorf("invalid attribute index dictionary type %d", valueType)
	}
	for i := range int(count) {
		var entry attributeIndexEntry
		if err := decodeAttributeIndexStreamValue(&decoder, &entry, valueType); err != nil {
			return nil, err
		}
		switch valueType {
		case attributeIndexString:
			dictionary.strings[i] = entry.stringValue
		case attributeIndexInt:
			dictionary.ints[i] = entry.intValue
		case attributeIndexDouble:
			dictionary.doubles[i] = entry.doubleValue
		case attributeIndexBool:
			dictionary.bools[i] = entry.boolValue
		}
	}
	if decoder.remaining() != 0 {
		return nil, errors.New("trailing data in attribute index dictionary")
	}
	return dictionary, nil
}

func (d *attributeIndexTypedDictionary) value(code uint64, destination *attributeIndexEntry) error {
	switch destination.valueType {
	case attributeIndexString:
		if code >= uint64(len(d.strings)) {
			return errors.New("attribute index dictionary code out of bounds")
		}
		destination.stringValue = d.strings[code]
	case attributeIndexInt:
		if code >= uint64(len(d.ints)) {
			return errors.New("attribute index dictionary code out of bounds")
		}
		destination.intValue = d.ints[code]
	case attributeIndexDouble:
		if code >= uint64(len(d.doubles)) {
			return errors.New("attribute index dictionary code out of bounds")
		}
		destination.doubleValue = d.doubles[code]
	case attributeIndexBool:
		if code >= uint64(len(d.bools)) {
			return errors.New("attribute index dictionary code out of bounds")
		}
		destination.boolValue = d.bools[code]
	default:
		return fmt.Errorf("invalid attribute index dictionary type %d", destination.valueType)
	}
	return nil
}
