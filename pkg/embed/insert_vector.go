package embed

import "github.com/stek0v/levara/internal/store"

// InsertVector supplies the producer version independently of the payload.
// The store checks it against the destination while holding its write fence.
func (c *Client) InsertVector(cm *store.CollectionManager, collection, id string, vector []float32, metadata any) error {
	return cm.InsertWithVersion(collection, id, vector, metadata, c.ContractVersion())
}
