-- Retain the active read owner when writes are frozen for maintenance.
ALTER TABLE exam_storage_routes_v2 ADD COLUMN active_storage VARCHAR(16) NOT NULL DEFAULT 'LEGACY';
UPDATE exam_storage_routes_v2 SET active_storage='V2' WHERE mode='V2';
ALTER TABLE exam_storage_routes_v2 ADD CONSTRAINT exam_active_storage CHECK (active_storage IN ('LEGACY','V2'));
