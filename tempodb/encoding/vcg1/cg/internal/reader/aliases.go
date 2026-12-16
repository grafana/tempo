package reader

import (
	"github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cg/internal/format"
)

type (
	Phys       = format.Phys
	ColSpec    = format.ColSpec
	FileSchema = format.FileSchema
	FileTable  = format.FileTable
	FileCol    = format.FileCol
	FileGroup  = format.FileGroup
	Trailer    = format.Trailer
	ZoneKind   = format.ZoneKind
	Zone       = format.Zone
	cursor     = format.Cursor
)

const (
	Magic             = format.Magic
	TrailerLen        = format.TrailerLen
	fileVersion       = format.FileVersion
	footerVariant     = format.FooterVariant
	numStreams        = format.NumStreams
	NullCode          = format.NullCode
	PhysInt32         = format.PhysInt32
	PhysInt64         = format.PhysInt64
	PhysDouble        = format.PhysDouble
	PhysBool          = format.PhysBool
	PhysBytes         = format.PhysBytes
	EncPlain          = format.EncPlain
	EncRLEDict        = format.EncRLEDict
	EncDeltaBinary    = format.EncDeltaBinary
	EncDeltaLength    = format.EncDeltaLength
	ZoneNone          = format.ZoneNone
	ZoneInt           = format.ZoneInt
	ZoneBytes         = format.ZoneBytes
	AtOwner           = format.AtOwner
	ElAttrRow         = format.ElAttrRow
	VColNone          = format.VColNone
	GroupStructured   = format.GroupStructured
	GroupSemiRowMajor = format.GroupSemiRowMajor
	GroupSemiKeyMajor = format.GroupSemiKeyMajor
)

var (
	errShort         = format.ErrShort
	VColPhys         = format.VColPhys
	SemiEntryCols    = format.SemiEntryCols
	SemiElemCols     = format.SemiElemCols
	ParseTrailer     = format.ParseTrailer
	decodeFileSchema = format.DecodeFileSchemaCursor
	putUvarint       = format.PutUvarint
	putBytes         = format.PutBytes
)
