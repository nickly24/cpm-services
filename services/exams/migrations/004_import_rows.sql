-- Per-row previews retain native session identity, hash and expiry semantics.
CREATE TABLE IF NOT EXISTS exam_import_metadata_v2 (
 session_id CHAR(36) NOT NULL PRIMARY KEY,
 revision BIGINT NOT NULL,
 validation_hash CHAR(64) NOT NULL,
 summary JSON NOT NULL,
 CONSTRAINT import_metadata_session FOREIGN KEY(session_id) REFERENCES exams_imports_v1(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
CREATE TABLE IF NOT EXISTS exam_import_rows_v2 (
 session_id CHAR(36) NOT NULL,
 row_id VARCHAR(64) NOT NULL,
 source_row INT NOT NULL,
 position_no INT NOT NULL,
 excluded BOOLEAN NOT NULL,
 has_errors BOOLEAN NOT NULL,
 data JSON NOT NULL,
 data_hash CHAR(64) NOT NULL,
 PRIMARY KEY(session_id,row_id),
 UNIQUE KEY import_row_position(session_id,position_no),
 KEY import_row_errors(session_id,excluded,has_errors,position_no),
 CONSTRAINT import_row_session FOREIGN KEY(session_id) REFERENCES exams_imports_v1(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
