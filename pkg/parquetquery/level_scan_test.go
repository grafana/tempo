package parquetquery

import (
	"fmt"
	"math/rand/v2"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFindNthByte(t *testing.T) {
	naiveFindNth := func(data []byte, val byte, nth int) int {
		if nth < 0 {
			return len(data)
		}
		for i, b := range data {
			if b == val {
				if nth == 0 {
					return i
				}
				nth--
			}
		}
		return len(data)
	}

	rng := rand.New(rand.NewPCG(1, 2))
	lengths := []int{0, 1, 7, 15, 31, 32, 33, 64, 255, 256, 257, 512, 1000}

	for _, n := range lengths {
		data := make([]byte, n)
		for i := range data {
			data[i] = byte(rng.IntN(6))
		}
		for val := range byte(6) {
			wantCount := countByte(data, val)
			for _, nth := range []int{-1, 0, 1, 7, 8, 9, wantCount / 2, wantCount - 1, wantCount, wantCount + 10} {
				require.Equal(t, naiveFindNth(data, val, nth), findNthByte(data, val, nth),
					"findNthByte len=%d val=%d nth=%d", n, val, nth)
			}
		}
	}
}

func TestLastIndexByteLessThan(t *testing.T) {
	naiveLastLess := func(data []byte, threshold byte) int {
		for i := len(data) - 1; i >= 0; i-- {
			if data[i] < threshold {
				return i
			}
		}
		return -1
	}

	data := make([]byte, 256)
	for i := range data {
		data[i] = byte(i)
	}
	for threshold := range 256 {
		th := byte(threshold)
		for _, subLen := range []int{0, 1, 31, 32, 33, 64, 128, 256} {
			sub := data[:subLen]
			require.Equal(t, naiveLastLess(sub, th), lastIndexByteLessThan(sub, th),
				"len=%d threshold=%d", subLen, threshold)
		}
	}
}

func TestAdvanceRowNumberBulkMatchesScalar(t *testing.T) {
	rng := rand.New(rand.NewPCG(42, 99))

	for maxRep := 0; maxRep <= 4; maxRep++ {
		for maxDef := maxRep; maxDef <= maxRep+1; maxDef++ {
			t.Run(fmt.Sprintf("maxRep=%d/maxDef=%d", maxRep, maxDef), func(t *testing.T) {
				const totalSlots = 400
				rep := make([]byte, totalSlots)
				def := make([]byte, totalSlots)
				for i := range totalSlots {
					var r int
					if i == 0 || maxRep == 0 {
						r = 0
					} else {
						r = rng.IntN(maxRep + 1)
					}
					d := r + rng.IntN(maxDef-r+1)
					rep[i] = byte(r)
					def[i] = byte(d)
				}

				var repArg []byte
				if maxRep > 0 {
					repArg = rep
				}

				scalarRN := EmptyRowNumber()
				bulkRN := EmptyRowNumber()
				pos := 0
				for pos < totalSlots {
					step := 1 + rng.IntN(65)
					end := min(pos+step, totalSlots)

					for i := pos; i < end; i++ {
						r := 0
						if repArg != nil {
							r = int(repArg[i])
						}
						scalarRN.Next(r, int(def[i]), maxDef)
					}

					var repSlice []byte
					if repArg != nil {
						repSlice = repArg[pos:end]
					}
					advanceRowNumberBulk(&bulkRN, repSlice, def[pos:end], maxDef, maxDef)
					require.Equal(t, scalarRN, bulkRN, "pos=%d end=%d", pos, end)
					pos = end
				}
			})
		}
	}
}
