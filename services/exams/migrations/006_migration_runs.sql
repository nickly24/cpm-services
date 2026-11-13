-- Administrative migration journal only. Applying this DDL never switches storage.
CREATE TABLE IF NOT EXISTS exam_migration_runs_v2 (
 run_id CHAR(36) NOT NULL PRIMARY KEY,
 organization_id BIGINT NOT NULL, exam_id BIGINT NOT NULL,
 converter_version VARCHAR(64) NOT NULL, status VARCHAR(16) NOT NULL,
 route_epoch BIGINT NOT NULL, batch_size INT NOT NULL,
 source_revision BIGINT NOT NULL, source_next_id BIGINT NOT NULL,
 source_hash CHAR(64) NOT NULL, business_hash CHAR(64) NOT NULL, auxiliary_hash CHAR(64) NOT NULL,
 counts JSON NOT NULL, verified_hash CHAR(64) NULL,
 frozen_at DATETIME(6) NOT NULL, updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
 KEY migration_exam(organization_id,exam_id,frozen_at),
 CONSTRAINT migration_status CHECK(status IN ('FROZEN','COPYING','VERIFIED','ACTIVATED','ABORTED')),
 CONSTRAINT migration_exam_parent FOREIGN KEY(exam_id) REFERENCES exams_catalog_v1(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
CREATE TABLE IF NOT EXISTS exam_migration_checkpoints_v2 (
 run_id CHAR(36) NOT NULL, phase VARCHAR(96) NOT NULL, batch_no INT NOT NULL,
 row_count INT NOT NULL, batch_hash CHAR(64) NOT NULL,
 PRIMARY KEY(run_id,phase,batch_no),
 CONSTRAINT migration_checkpoint_run FOREIGN KEY(run_id) REFERENCES exam_migration_runs_v2(run_id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
CREATE TABLE IF NOT EXISTS exam_migration_imports_v2 (
 run_id CHAR(36) NOT NULL, session_id CHAR(36) NOT NULL,
 source_revision BIGINT NOT NULL, source_hash CHAR(64) NOT NULL,
 validation_hash CHAR(64) NOT NULL, row_count INT NOT NULL, already_normalized BOOLEAN NOT NULL,
 PRIMARY KEY(run_id,session_id),
 CONSTRAINT migration_import_run FOREIGN KEY(run_id) REFERENCES exam_migration_runs_v2(run_id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
CREATE TABLE IF NOT EXISTS exam_migration_receipts_v2 (
 run_id CHAR(36) NOT NULL, organization_id BIGINT NOT NULL, account_id BIGINT NOT NULL,
 idempotency_key VARCHAR(36) NOT NULL, division_id BIGINT NOT NULL,
 request_hash CHAR(64) NOT NULL, response_hash CHAR(64) NULL,
 status_code INT NOT NULL, created_at DATETIME(6) NOT NULL,
 PRIMARY KEY(run_id,account_id,idempotency_key),
 CONSTRAINT migration_receipt_run FOREIGN KEY(run_id) REFERENCES exam_migration_runs_v2(run_id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
