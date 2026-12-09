package gs

import (
	"errors"
	"math"
	"slices"
)

// xorPositions walks the diagonal grid used by the GS XOR transform, which was
// reconstructed from XIII's network overlay. It returns the grid side and, for
// each input index, its grid cell.
func xorPositions(length int) (int, []int, error) {
	if length < 0 || length > MaxPayload {
		return 0, nil, errors.New("gs: XOR payload exceeds the local 65535-byte limit")
	}
	side := int(math.Sqrt(float64(length)))
	for side*side > length {
		side--
	}
	for side*side < length {
		side++
	}
	positions := make([]int, length)
	column, row := 0, 0
	for i := range positions {
		if column < side {
			if row < 0 {
				row, column = column, 0
			}
		} else {
			column, row = row+2, side-1
		}
		positions[i] = column + row*side
		column++
		row--
	}
	return side, positions, nil
}

// XOREncrypt XORs each input byte with its index, then emits the occupied
// diagonal grid cells row by row.
func XOREncrypt(data []byte) ([]byte, error) {
	side, positions, err := xorPositions(len(data))
	if err != nil {
		return nil, err
	}
	grid := make([]int, side*side)
	for i := range grid {
		grid[i] = -1
	}
	for i, position := range positions {
		grid[position] = int(data[i] ^ byte(i+0x89))
	}
	out := make([]byte, 0, len(data))
	for _, value := range grid {
		if value >= 0 {
			out = append(out, byte(value))
		}
	}
	return out, nil
}

// XORDecrypt rebuilds the diagonal grid and reverses the per-index XOR.
func XORDecrypt(data []byte) ([]byte, error) {
	side, positions, err := xorPositions(len(data))
	if err != nil {
		return nil, err
	}
	grid := make([]byte, side*side)
	for i, position := range slices.Sorted(slices.Values(positions)) {
		grid[position] = data[i]
	}
	out := make([]byte, len(data))
	for i, position := range positions {
		out[i] = grid[position] ^ byte(i+0x89)
	}
	return out, nil
}
