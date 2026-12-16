package cg

import (
	"github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cg/internal/format"
)

// File format constants.
const (
	Magic         = format.Magic
	TrailerLen    = format.TrailerLen
	FileVersion   = format.FileVersion
	FooterVariant = format.FooterVariant
	NullCode      = format.NullCode
)

// Physical scalar types.
type Phys = format.Phys

const (
	PhysInt32  = format.PhysInt32
	PhysInt64  = format.PhysInt64
	PhysDouble = format.PhysDouble
	PhysBool   = format.PhysBool
	PhysBytes  = format.PhysBytes
)

// Schema column encodings.
const (
	ColEncDictStr     = format.ColEncDictStr
	ColEncRawBytes    = format.ColEncRawBytes
	ColEncDeltaInt    = format.ColEncDeltaInt
	ColEncPlainInt    = format.ColEncPlainInt
	ColEncPlainDouble = format.ColEncPlainDouble
	ColEncPlainBool   = format.ColEncPlainBool
	ColEncDictInt     = format.ColEncDictInt
)

// Schema group encodings.
const (
	GroupStructured   = format.GroupStructured
	GroupSemiRowMajor = format.GroupSemiRowMajor
	GroupSemiKeyMajor = format.GroupSemiKeyMajor
)

// Buffer value encodings.
const (
	EncPlain       = format.EncPlain
	EncRLEDict     = format.EncRLEDict
	EncDeltaBinary = format.EncDeltaBinary
	EncDeltaLength = format.EncDeltaLength
)

// Zone map kinds.
type ZoneKind = format.ZoneKind

const (
	ZoneNone  = format.ZoneNone
	ZoneInt   = format.ZoneInt
	ZoneBytes = format.ZoneBytes
)

// Semi-structured value types and column indices.
const (
	AtOwner       = format.AtOwner
	AtKey         = format.AtKey
	AtVType       = format.AtVType
	AtStr         = format.AtStr
	AtStrRaw      = format.AtStrRaw
	AtInt         = format.AtInt
	AtDbl         = format.AtDbl
	AtBool        = format.AtBool
	AtUnsupported = format.AtUnsupported

	ElAttrRow = format.ElAttrRow
	ElStr     = format.ElStr
	ElStrRaw  = format.ElStrRaw
	ElInt     = format.ElInt
	ElDbl     = format.ElDbl
	ElBool    = format.ElBool

	VTStr         = format.VTStr
	VTInt         = format.VTInt
	VTDouble      = format.VTDouble
	VTBool        = format.VTBool
	VTStrArr      = format.VTStrArr
	VTIntArr      = format.VTIntArr
	VTDoubleArr   = format.VTDoubleArr
	VTBoolArr     = format.VTBoolArr
	VTEmptyArr    = format.VTEmptyArr
	VTUnsupported = format.VTUnsupported
	VTEmpty       = format.VTEmpty

	VColStr    = format.VColStr
	VColStrRaw = format.VColStrRaw
	VColInt    = format.VColInt
	VColDbl    = format.VColDbl
	VColBool   = format.VColBool
	VColNone   = format.VColNone
)

// Schema and metadata types.
type (
	Trailer    = format.Trailer
	Zone       = format.Zone
	ColSpec    = format.ColSpec
	FileSchema = format.FileSchema
	FileTable  = format.FileTable
	FileCol    = format.FileCol
	FileGroup  = format.FileGroup
)

var (
	// SemiEntryCols is the fixed column schema of a row-major semi-structured entry stream.
	SemiEntryCols = format.SemiEntryCols
	// SemiElemCols is the fixed column schema of a row-major semi-structured array-element stream.
	SemiElemCols = format.SemiElemCols
	// VColPhys is the physical type of each key-major run value column.
	VColPhys = format.VColPhys
)

// ParseTrailer validates and decodes the 10-byte CG file trailer.
func ParseTrailer(b []byte) (Trailer, error) { return format.ParseTrailer(b) }

// DecodeFileSchema decodes a FileSchema from raw bytes.
func DecodeFileSchema(raw []byte) (*FileSchema, error) { return format.DecodeFileSchema(raw) }
