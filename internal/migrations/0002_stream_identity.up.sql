ALTER TABLE synced_items ADD COLUMN media_type TEXT NOT NULL DEFAULT '';
ALTER TABLE synced_items ADD COLUMN content_hash TEXT NOT NULL DEFAULT '';
