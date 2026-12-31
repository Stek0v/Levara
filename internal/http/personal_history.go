package http

// Ordered EXCEPT lets SQLite merge existing indexes instead of looking up
// every random ID in the other table. Keep the original transaction and
// conflict checks, even for an apparently current catalog.
var memorySyncSQLiteBackfill = []string{
	`INSERT INTO memory_sync_incarnations(memory_id,owner_id,collection_name,logical_key,original_key_resolved,generation,state_revision,state)
		SELECT id,COALESCE(owner_id,''),COALESCE(collection_name,''),key,
			CASE WHEN COALESCE(superseded_by,'')='' AND valid_until IS NULL THEN 1 ELSE 0 END,0,0,
			CASE WHEN COALESCE(superseded_by,'')='' AND valid_until IS NULL THEN 'active' ELSE 'retired' END
		FROM memories WHERE id IS NULL OR id IN (
			SELECT id FROM memories EXCEPT SELECT memory_id FROM memory_sync_incarnations ORDER BY 1
		) ON CONFLICT(memory_id) DO NOTHING`,
	memorySyncRestoreDeletions,
	// A head cannot lag generation zero. Compare only the three indexed
	// identity columns for missing heads, then check positive generations.
	// Resolve missing keys from all their generations before taking MAX.
	`INSERT INTO memory_sync_heads(owner_id,collection_name,logical_key,generation)
		SELECT owner_id,collection_name,logical_key,MAX(generation) FROM (
			SELECT i.owner_id,i.collection_name,i.logical_key,i.generation
			FROM (
				SELECT owner_id,collection_name,logical_key FROM memory_sync_incarnations
				EXCEPT SELECT owner_id,collection_name,logical_key FROM memory_sync_heads ORDER BY 1,2,3
			) missing CROSS JOIN memory_sync_incarnations i USING(owner_id,collection_name,logical_key)
			WHERE i.original_key_resolved=1
			UNION ALL
			SELECT i.owner_id,i.collection_name,i.logical_key,i.generation
			FROM memory_sync_incarnations i CROSS JOIN memory_sync_heads h USING(owner_id,collection_name,logical_key)
			WHERE i.generation>0 AND i.original_key_resolved=1 AND h.generation<i.generation
		) GROUP BY owner_id,collection_name,logical_key
		ON CONFLICT(owner_id,collection_name,logical_key) DO UPDATE SET generation=excluded.generation
		WHERE memory_sync_heads.generation<excluded.generation`,
	`INSERT INTO memory_sync_aliases(alias_id,memory_id)
		SELECT memory_id,memory_id FROM (
			SELECT memory_id FROM memory_sync_incarnations
			EXCEPT SELECT alias_id FROM memory_sync_aliases WHERE alias_id IS NOT NULL ORDER BY 1
		) WHERE true ON CONFLICT(alias_id) DO NOTHING`,
}

const memorySyncRestoreDeletions = `INSERT INTO memory_sync_incarnations(memory_id,owner_id,collection_name,logical_key,original_key_resolved,generation,state_revision,state)
		SELECT memory_id,owner_id,collection_name,key,0,0,0,'deleted'
		FROM memory_sync_deletions d WHERE NOT EXISTS (
			SELECT 1 FROM memory_sync_incarnations i WHERE i.memory_id=d.memory_id
		) ON CONFLICT(memory_id) DO NOTHING`

// When both derived tables are empty, scan rows in bulk. Building a set
// of every missing key would sort the entire project and probe it again.
var memorySyncSQLiteRebuild = []string{
	memorySyncRestoreRows,
	memorySyncRestoreDeletions,
	`INSERT INTO memory_sync_heads(owner_id,collection_name,logical_key,generation)
		SELECT owner_id,collection_name,logical_key,MAX(generation) FROM memory_sync_incarnations
		WHERE original_key_resolved=1 GROUP BY owner_id,collection_name,logical_key`,
	`INSERT INTO memory_sync_aliases(alias_id,memory_id)
		SELECT memory_id,memory_id FROM memory_sync_incarnations`,
}
