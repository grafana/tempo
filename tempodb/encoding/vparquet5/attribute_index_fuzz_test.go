package vparquet5

import "testing"

func FuzzAttributeIndexDirectory(f *testing.F) {
	f.Add([]byte{})
	f.Add(marshalAttributeIndexDirectory(&attributeIndexDirectory{}))
	f.Add([]byte{1, 0, 0, 0})
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 1<<20 {
			t.Skip()
		}
		directory, err := unmarshalAttributeIndexDirectory(data)
		if err == nil {
			_ = marshalAttributeIndexDirectory(&directory)
		}
	})
}

func FuzzAttributeIndexRunPayload(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{0, 1, 2, 3, 4})
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 1<<20 {
			t.Skip()
		}
		payload := attributeIndexRunPayload{
			dictionaryData:      data,
			valuesData:          data,
			dictionaryRawLength: 1 << 20,
			valuesRawLength:     1 << 20,
		}
		for _, dictionary := range []bool{true, false} {
			_, _ = streamAttributeIndexRun(payload, attributeIndexString, dictionary, 1, 0, 1, func(attributeIndexEntry) bool { return false })
			_, _ = streamAttributeIndexDictionary(payload, attributeIndexString, func(attributeIndexEntry) bool { return false })
		}
	})
}

func FuzzAttributeIndexTrailer(f *testing.F) {
	f.Add(make([]byte, attributeIndexTrailerSize))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 1<<20 {
			t.Skip()
		}
		_, _ = readAttributeIndexTrailer(data)
	})
}
