//go:build !purego && go1.27

package store

// dotBlocks consumes exactly 16*blocks floats from each input, blocks > 0.
//
//go:noescape
func dotBlocks(x, y *float32, blocks int) float32

// denseScreenDistance is only a rejection filter. Scores use dist.
func denseScreenDistance(x, y []float32) float32 {
	n := len(x) &^ 15
	if n == 0 || len(x) != len(y) {
		return distScalar(x, y)
	}
	dot := dotBlocks(&x[0], &y[0], n/16)
	for i := n; i < len(x); i++ {
		dot += x[i] * y[i]
	}
	return 1 - dot
}
