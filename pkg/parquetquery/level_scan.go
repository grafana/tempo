package parquetquery

import "bytes"

// findInt32Equal returns the index of the first element in data equal to target,
// or len(data) if not found.
func findInt32Equal(data []int32, target int32) int {
	for i, v := range data {
		if v == target {
			return i
		}
	}
	return len(data)
}

// findInt32NotEqual returns the index of the first element in data not equal to exclude,
// or len(data) if all elements equal exclude.
func findInt32NotEqual(data []int32, exclude int32) int {
	for i, v := range data {
		if v != exclude {
			return i
		}
	}
	return len(data)
}

// findInt32Equal2 returns the index of the first element in data equal to t0 or t1,
// or len(data) if not found.
func findInt32Equal2(data []int32, t0, t1 int32) int {
	for i, v := range data {
		if v == t0 || v == t1 {
			return i
		}
	}
	return len(data)
}

// findInt32Equal4 returns the index of the first element in data equal to any of t0..t3,
// or len(data) if not found.
func findInt32Equal4(data []int32, t0, t1, t2, t3 int32) int {
	for i, v := range data {
		if v == t0 || v == t1 || v == t2 || v == t3 {
			return i
		}
	}
	return len(data)
}

// countByte returns the number of occurrences of val in data.
// For slices of 32+ bytes, bytes.Count lowers to runtime/internal/bytealg.Count,
// which uses AVX2 on amd64 and NEON on arm64.
func countByte(data []byte, val byte) int {
	if len(data) < 32 {
		c := 0
		for _, b := range data {
			if b == val {
				c++
			}
		}
		return c
	}
	var b [1]byte
	b[0] = val
	return bytes.Count(data, b[:])
}

// findNthByte returns the index of the (nth+1)-th occurrence (0-indexed) of val in data,
// or len(data) if fewer than nth+1 occurrences exist.
//
// It accelerates large skips using bytes.Count (SIMD on amd64/arm64) in 256-byte chunks
// and small skips using bytes.IndexByte (SIMD on amd64/arm64).
func findNthByte(data []byte, val byte, nth int) int {
	if nth < 0 {
		return len(data)
	}
	if nth == 0 {
		if idx := bytes.IndexByte(data, val); idx >= 0 {
			return idx
		}
		return len(data)
	}

	const chunkSize = 256
	i := 0
	for len(data)-i >= chunkSize && nth >= 8 {
		c := countByte(data[i:i+chunkSize], val)
		if c <= nth {
			nth -= c
			i += chunkSize
			continue
		}
		// The target occurrence lies inside data[i : i+chunkSize].
		end := i + chunkSize
		for j := i; j < end; j++ {
			if data[j] == val {
				if nth == 0 {
					return j
				}
				nth--
			}
		}
		return len(data)
	}

	if nth < 8 {
		for {
			idx := bytes.IndexByte(data[i:], val)
			if idx < 0 {
				return len(data)
			}
			i += idx
			if nth == 0 {
				return i
			}
			nth--
			i++
		}
	}

	for j := i; j < len(data); j++ {
		if data[j] == val {
			if nth == 0 {
				return j
			}
			nth--
		}
	}
	return len(data)
}

// lastIndexByteLessThan returns the largest index i in data where data[i] < threshold,
// or -1 if no such byte exists.
func lastIndexByteLessThan(data []byte, threshold byte) int {
	if threshold == 0 {
		return -1
	}
	if threshold == 1 {
		return bytes.LastIndexByte(data, 0)
	}
	for i := len(data) - 1; i >= 0; i-- {
		if data[i] < threshold {
			return i
		}
	}
	return -1
}

// advanceRowNumberBulk advances curr across a non-empty range of slots described by
// repLevels and defLevels, producing the exact same RowNumber as calling
// curr.Next(int(repLevels[i]), int(defLevels[i]), maxDef) for each slot i.
//
// When repLevels is nil (a non-repeated column), every slot has repetition level 0.
// When defLevels is nil (a required column), every slot has definition level colMaxDef.
func advanceRowNumberBulk(curr *RowNumber, repLevels, defLevels []byte, colMaxDef, maxDef int) {
	if repLevels == nil {
		n := len(defLevels)
		if n == 0 {
			return
		}
		curr[0] += int32(n)
		lastDef := int(defLevels[n-1])
		for i := 1; i <= lastDef; i++ {
			curr[i] = 0
		}
		for i := lastDef + 1; i < len(curr) && i <= maxDef; i++ {
			curr[i] = -1
		}
		return
	}

	n := len(repLevels)
	if n == 0 {
		return
	}

	lastDef := colMaxDef
	if defLevels != nil {
		lastDef = int(defLevels[n-1])
	}

	// Level 0 is never reset by any repetition level, only incremented when rep == 0.
	curr[0] += int32(countByte(repLevels, 0))

	// For each level L in 1..lastDef:
	//   - If there is a last slot p with repLevels[p] < L, slot p reset curr[L] to 0
	//     (when L <= defLevels[p]) or -1 (when L > defLevels[p]), and every subsequent
	//     slot with rep == L incremented curr[L].
	//   - Otherwise curr[L] was never reset and only incremented by slots with rep == L.
	for l := 1; l <= lastDef; l++ {
		p := lastIndexByteLessThan(repLevels, byte(l))
		if p >= 0 {
			base := int32(0)
			if defLevels != nil && l > int(defLevels[p]) {
				base = -1
			}
			curr[l] = base + int32(countByte(repLevels[p+1:], byte(l)))
		} else {
			curr[l] += int32(countByte(repLevels, byte(l)))
		}
	}

	// Levels strictly past the final slot's definition level are undefined (-1).
	for l := lastDef + 1; l < len(curr) && l <= maxDef; l++ {
		curr[l] = -1
	}
}
