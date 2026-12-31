//go:build !arm64 || purego || !go1.27

package store

func denseScreenDistance(x, y []float32) float32 {
	return distScalar(x, y)
}
