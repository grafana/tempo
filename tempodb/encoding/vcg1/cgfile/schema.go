package cgfile

// Column encodings recorded in the footer schema (CG v4).
const (
	ColEncDictStr     = 0
	ColEncRawBytes    = 1
	ColEncDeltaInt    = 2
	ColEncPlainInt    = 3
	ColEncPlainDouble = 4
	ColEncPlainBool   = 5
	ColEncDictInt     = 6
)

// Group encodings recorded in the footer schema.
const (
	GroupStructured   = 0
	GroupSemiRowMajor = 1
	GroupSemiKeyMajor = 2
)

// FileCol is one column of a schema table: scalar, or semi-structured.
type FileCol struct {
	Name     string
	Semi     bool
	Phys     Phys
	Enc      uint8
	Nullable bool
	Zone     bool
}

// FileGroup is one column group of a schema table. Optional sizes are -1 when unset.
type FileGroup struct {
	Name                         string
	Cols                         []int
	Enc                          uint8
	Carry                        []int // key-major: carried integer column indices
	PageBytes, ChunkBytes, Flush int
	CutWith                      int
}

// FileTable is one table of a schema.
type FileTable struct {
	Name   string
	Cols   []FileCol
	Groups []FileGroup
}

// FileSchema is the self-describing schema stored in the file footer.
type FileSchema struct {
	Tables []FileTable
}
