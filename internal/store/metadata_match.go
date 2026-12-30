package store

// RecordMetadataMatches verifies a lexical projection against its current native
// record. Hold both read locks through the comparison so neither a collection
// cutover nor a parent replacement can swap the record during the lookup.
func (cm *CollectionManager) RecordMetadataMatches(collection, id, expected string) bool {
	if cm == nil || expected == "" {
		return false
	}
	db, release, err := cm.Acquire(collection)
	if err != nil {
		return false
	}
	defer release()
	db.mu.RLock()
	defer db.mu.RUnlock()
	idx, ok := db.index[id]
	if !ok {
		return false
	}
	data, err := db.disk.Read(db.metaLocs[idx])
	// Historical WALs may contain a standalone tail. Reuse the native
	// same-anchor check while the index and its lineage share the read lock.
	return err == nil && string(data) == expected && db.archive.AdmitLive(id, data, nil) == nil
}
