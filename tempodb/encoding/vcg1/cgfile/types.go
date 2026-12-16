package cgfile

// Phys is the physical type of a column.
type Phys uint8

const (
	PhysInt32 Phys = iota
	PhysInt64
	PhysDouble
	PhysBool
	PhysBytes
)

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
