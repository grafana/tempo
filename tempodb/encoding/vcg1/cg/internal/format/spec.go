package format

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
)

const (
	// Magic starts the file and ends the trailer.
	Magic = "TCG1"
	// TrailerLen is the size of the trailer at the end of the file.
	TrailerLen = 10

	FileVersion   = 4
	FooterVariant = 1
	NumStreams    = 12

	// NullCode is the dictionary code of a null row.
	NullCode = math.MaxUint32
)

// Trailer is the last TrailerLen bytes of the file.
type Trailer struct {
	FooterLen uint32 // compressed footer bytes, right before the trailer
	Variant   uint8
	Version   uint8
}

// ParseTrailer validates and decodes the trailer.
func ParseTrailer(b []byte) (Trailer, error) {
	if len(b) != TrailerLen {
		return Trailer{}, fmt.Errorf("cg: trailer is %d bytes, want %d", len(b), TrailerLen)
	}
	if string(b[6:10]) != Magic {
		return Trailer{}, errors.New("cg: bad trailer magic")
	}
	t := Trailer{FooterLen: binary.LittleEndian.Uint32(b[0:4]), Variant: b[4], Version: b[5]}
	if t.Version != FileVersion {
		return t, fmt.Errorf("cg: unsupported version %d (want %d)", t.Version, FileVersion)
	}
	if t.Variant != FooterVariant {
		return t, fmt.Errorf("cg: unsupported footer variant %d", t.Variant)
	}
	return t, nil
}

// Phys is the physical type of a scalar column.
type Phys uint8

const (
	PhysInt32 Phys = iota
	PhysInt64
	PhysDouble
	PhysBool
	PhysBytes
)

// Buffer value encodings (buffer flags bits 0-2).
const (
	EncPlain       = 0
	EncRLEDict     = 1
	EncDeltaBinary = 2
	EncDeltaLength = 3
)

// ZoneKind is the kind of per-page min/max zone map in a buffer descriptor.
type ZoneKind uint8

const (
	ZoneNone ZoneKind = iota
	ZoneInt
	ZoneBytes
)

// Zone is a buffer's min/max zone map as stored in the footer.
type Zone struct {
	Kind       ZoneKind
	Min, Max   int64
	BMin, BMax []byte
}

// Row-major semi-structured entry columns.
const (
	AtOwner = iota
	AtKey
	AtVType
	AtStr
	AtStrRaw
	AtInt
	AtDbl
	AtBool
	AtUnsupported
)

// Row-major semi-structured array-element columns.
const (
	ElAttrRow = iota
	ElStr
	ElStrRaw
	ElInt
	ElDbl
	ElBool
)

// Value type ids (row-major vtype and key-major run vtype).
const (
	VTStr = iota
	VTInt
	VTDouble
	VTBool
	VTStrArr
	VTIntArr
	VTDoubleArr
	VTBoolArr
	VTEmptyArr
	VTUnsupported
	VTEmpty
)

// Run value columns (vcol), relative to the key-major value columns.
const (
	VColStr    = 0
	VColStrRaw = 1
	VColInt    = 2
	VColDbl    = 3
	VColBool   = 4
	VColNone   = 0xff
)

// VColPhys is the physical type of each run value column.
var VColPhys = [5]Phys{PhysBytes, PhysBytes, PhysInt64, PhysDouble, PhysBool}

// ColSpec describes one column of a table.
type ColSpec struct {
	Name   string
	Phys   Phys
	Opt    bool // nullable: buffers may carry def levels
	Stored bool // false: carry-only or virtual columns
	Zone   bool // per-page min/max in the footer
}

func col(name string, p Phys) ColSpec  { return ColSpec{Name: name, Phys: p, Stored: true} }
func opt(name string, p Phys) ColSpec  { return ColSpec{Name: name, Phys: p, Opt: true, Stored: true} }
func zone(name string, p Phys) ColSpec { return ColSpec{Name: name, Phys: p, Stored: true, Zone: true} }

// SemiEntryCols is the fixed column schema of a row-major semi-structured entry stream.
var SemiEntryCols = []ColSpec{
	zone("owner_row", PhysInt32), col("key", PhysBytes), col("vtype", PhysInt32),
	opt("str", PhysBytes), opt("str_raw", PhysBytes), opt("int", PhysInt64), opt("dbl", PhysDouble),
	opt("bool", PhysBool), opt("unsupported", PhysBytes),
}

// SemiElemCols is the fixed column schema of a row-major semi-structured array-element stream.
var SemiElemCols = []ColSpec{
	zone("attr_row", PhysInt32), opt("str", PhysBytes), opt("str_raw", PhysBytes), opt("int", PhysInt64),
	opt("dbl", PhysDouble), opt("bool", PhysBool),
}
