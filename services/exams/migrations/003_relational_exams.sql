-- Additive Exams v2 storage. No existing data is rewritten or activated by this DDL.
CREATE TABLE IF NOT EXISTS exam_storage_routes_v2 (
 organization_id BIGINT NOT NULL, exam_id BIGINT NOT NULL,
 mode VARCHAR(16) NOT NULL DEFAULT 'LEGACY', epoch BIGINT NOT NULL DEFAULT 0,
 PRIMARY KEY (organization_id,exam_id),
 CONSTRAINT exam_storage_mode CHECK (mode IN ('LEGACY','FROZEN','COPYING','VERIFIED','V2'))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
CREATE TABLE IF NOT EXISTS exam_id_blocks_v2 (
 organization_id BIGINT NOT NULL, exam_id BIGINT NOT NULL, next_id BIGINT NOT NULL,
 PRIMARY KEY (organization_id,exam_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
CREATE TABLE IF NOT EXISTS exam_headers_v2 (
 organization_id BIGINT NOT NULL, exam_id BIGINT NOT NULL,
 owner_division_id BIGINT NOT NULL, direction_id BIGINT NOT NULL, name VARCHAR(250) NOT NULL, exam_type VARCHAR(32) NOT NULL,
 data JSON NOT NULL, data_hash CHAR(64) NOT NULL,
 PRIMARY KEY (organization_id,exam_id),
 KEY exam_headers_owner (organization_id,owner_division_id,exam_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
CREATE TABLE IF NOT EXISTS exam_placements_v2 (
 organization_id BIGINT NOT NULL, exam_id BIGINT NOT NULL, division_id BIGINT NOT NULL,
 definition_key CHAR(64) NOT NULL DEFAULT '',
 data JSON NOT NULL, data_hash CHAR(64) NOT NULL,
 PRIMARY KEY (organization_id,exam_id,division_id),
 KEY exam_placements_division (organization_id,division_id,exam_id), CONSTRAINT exam_placements_v2_parent FOREIGN KEY (organization_id,exam_id) REFERENCES exam_headers_v2 (organization_id,exam_id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
CREATE TABLE IF NOT EXISTS exam_parts_v2 (
 organization_id BIGINT NOT NULL, exam_id BIGINT NOT NULL, id BIGINT NOT NULL,
 position_no INT NOT NULL,
 data JSON NOT NULL, data_hash CHAR(64) NOT NULL,
 PRIMARY KEY (organization_id,exam_id,id),
 CONSTRAINT exam_parts_v2_parent FOREIGN KEY (organization_id,exam_id) REFERENCES exam_headers_v2 (organization_id,exam_id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
CREATE TABLE IF NOT EXISTS exam_questions_v2 (
 organization_id BIGINT NOT NULL, exam_id BIGINT NOT NULL, id BIGINT NOT NULL,
 part_id BIGINT NOT NULL, position_no INT NOT NULL,
 data JSON NOT NULL, data_hash CHAR(64) NOT NULL,
 PRIMARY KEY (organization_id,exam_id,id),
 KEY exam_questions_part (organization_id,exam_id,part_id,id), CONSTRAINT exam_questions_v2_parent FOREIGN KEY (organization_id,exam_id) REFERENCES exam_headers_v2 (organization_id,exam_id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
CREATE TABLE IF NOT EXISTS exam_definitions_v2 (
 organization_id BIGINT NOT NULL, exam_id BIGINT NOT NULL, definition_key CHAR(64) NOT NULL,

 data JSON NOT NULL, data_hash CHAR(64) NOT NULL,
 PRIMARY KEY (organization_id,exam_id,definition_key),
 CONSTRAINT exam_definitions_v2_parent FOREIGN KEY (organization_id,exam_id) REFERENCES exam_headers_v2 (organization_id,exam_id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
CREATE TABLE IF NOT EXISTS exam_definition_parts_v2 (
 organization_id BIGINT NOT NULL, exam_id BIGINT NOT NULL, definition_key CHAR(64) NOT NULL, id BIGINT NOT NULL,
 position_no INT NOT NULL,
 data JSON NOT NULL, data_hash CHAR(64) NOT NULL,
 PRIMARY KEY (organization_id,exam_id,definition_key,id),
 CONSTRAINT exam_definition_parts_v2_parent FOREIGN KEY (organization_id,exam_id,definition_key) REFERENCES exam_definitions_v2 (organization_id,exam_id,definition_key) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
CREATE TABLE IF NOT EXISTS exam_definition_questions_v2 (
 organization_id BIGINT NOT NULL, exam_id BIGINT NOT NULL, definition_key CHAR(64) NOT NULL, id BIGINT NOT NULL,
 part_id BIGINT NOT NULL, position_no INT NOT NULL,
 data JSON NOT NULL, data_hash CHAR(64) NOT NULL,
 PRIMARY KEY (organization_id,exam_id,definition_key,id),
 KEY definition_questions_part (organization_id,exam_id,definition_key,part_id,id), CONSTRAINT exam_definition_questions_v2_parent FOREIGN KEY (organization_id,exam_id,definition_key) REFERENCES exam_definitions_v2 (organization_id,exam_id,definition_key) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
CREATE TABLE IF NOT EXISTS exam_commissions_v2 (
 organization_id BIGINT NOT NULL, exam_id BIGINT NOT NULL, division_id BIGINT NOT NULL, id BIGINT NOT NULL,
 position_no INT NOT NULL,
 data JSON NOT NULL, data_hash CHAR(64) NOT NULL,
 PRIMARY KEY (organization_id,exam_id,division_id,id),
 CONSTRAINT exam_commissions_v2_parent FOREIGN KEY (organization_id,exam_id,division_id) REFERENCES exam_placements_v2 (organization_id,exam_id,division_id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
CREATE TABLE IF NOT EXISTS exam_commission_members_v2 (
 organization_id BIGINT NOT NULL, exam_id BIGINT NOT NULL, division_id BIGINT NOT NULL, commission_id BIGINT NOT NULL, account_id BIGINT NOT NULL,
 position_no INT NOT NULL,
 data JSON NOT NULL, data_hash CHAR(64) NOT NULL,
 PRIMARY KEY (organization_id,exam_id,division_id,commission_id,account_id),
 KEY commission_member_account (organization_id,division_id,account_id,exam_id,commission_id), CONSTRAINT exam_commission_members_v2_parent FOREIGN KEY (organization_id,exam_id,division_id,commission_id) REFERENCES exam_commissions_v2 (organization_id,exam_id,division_id,id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
CREATE TABLE IF NOT EXISTS exam_assignments_v2 (
 organization_id BIGINT NOT NULL, exam_id BIGINT NOT NULL, division_id BIGINT NOT NULL, id BIGINT NOT NULL,
 student_account_id BIGINT NOT NULL, attempt_no INT NOT NULL, history_generation BIGINT NOT NULL, position_no INT NOT NULL,
 data JSON NOT NULL, data_hash CHAR(64) NOT NULL,
 PRIMARY KEY (organization_id,exam_id,division_id,id),
 UNIQUE KEY assignment_student (organization_id,exam_id,division_id,student_account_id,history_generation,attempt_no), CONSTRAINT exam_assignments_v2_parent FOREIGN KEY (organization_id,exam_id,division_id) REFERENCES exam_placements_v2 (organization_id,exam_id,division_id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
CREATE TABLE IF NOT EXISTS exam_assignment_members_v2 (
 organization_id BIGINT NOT NULL, exam_id BIGINT NOT NULL, division_id BIGINT NOT NULL, assignment_id BIGINT NOT NULL, account_id BIGINT NOT NULL,
 position_no INT NOT NULL,
 data JSON NOT NULL, data_hash CHAR(64) NOT NULL,
 PRIMARY KEY (organization_id,exam_id,division_id,assignment_id,account_id),
 KEY assignment_member_account (organization_id,division_id,account_id,exam_id,assignment_id), CONSTRAINT exam_assignment_members_v2_parent FOREIGN KEY (organization_id,exam_id,division_id,assignment_id) REFERENCES exam_assignments_v2 (organization_id,exam_id,division_id,id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
CREATE TABLE IF NOT EXISTS exam_privileges_v2 (
 organization_id BIGINT NOT NULL, exam_id BIGINT NOT NULL, division_id BIGINT NOT NULL, student_account_id BIGINT NOT NULL,

 data JSON NOT NULL, data_hash CHAR(64) NOT NULL,
 PRIMARY KEY (organization_id,exam_id,division_id,student_account_id),
 CONSTRAINT exam_privileges_v2_parent FOREIGN KEY (organization_id,exam_id,division_id) REFERENCES exam_placements_v2 (organization_id,exam_id,division_id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
CREATE TABLE IF NOT EXISTS exam_attempts_v2 (
 organization_id BIGINT NOT NULL, exam_id BIGINT NOT NULL, division_id BIGINT NOT NULL, id BIGINT NOT NULL,
 assignment_id BIGINT NOT NULL, student_account_id BIGINT NOT NULL, history_generation BIGINT NOT NULL, status VARCHAR(32) NOT NULL, state_version BIGINT NOT NULL, definition_key CHAR(64) NOT NULL DEFAULT '', ov_status VARCHAR(16) NULL, ov_comment TEXT NULL, ov_revision BIGINT NOT NULL DEFAULT 0, position_no INT NOT NULL,
 data JSON NOT NULL, data_hash CHAR(64) NOT NULL,
 PRIMARY KEY (organization_id,exam_id,division_id,id),
 UNIQUE KEY attempt_assignment (organization_id,exam_id,division_id,assignment_id,history_generation), KEY attempt_student (organization_id,exam_id,division_id,student_account_id,id), KEY attempt_status (organization_id,exam_id,division_id,status,id), CONSTRAINT ov_status_v2 CHECK (ov_status IS NULL OR ov_status IN ('accepted','remarks','missing')), CONSTRAINT ov_comment_v2 CHECK (ov_comment IS NULL OR (ov_status IS NOT NULL AND ov_status='remarks')), CONSTRAINT exam_attempts_v2_parent FOREIGN KEY (organization_id,exam_id,division_id,assignment_id) REFERENCES exam_assignments_v2 (organization_id,exam_id,division_id,id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
CREATE TABLE IF NOT EXISTS exam_attempt_members_v2 (
 organization_id BIGINT NOT NULL, exam_id BIGINT NOT NULL, division_id BIGINT NOT NULL, attempt_id BIGINT NOT NULL, account_id BIGINT NOT NULL,
 position_no INT NOT NULL,
 data JSON NOT NULL, data_hash CHAR(64) NOT NULL,
 PRIMARY KEY (organization_id,exam_id,division_id,attempt_id,account_id),
 KEY attempt_member_account (organization_id,division_id,account_id,exam_id,attempt_id), CONSTRAINT exam_attempt_members_v2_parent FOREIGN KEY (organization_id,exam_id,division_id,attempt_id) REFERENCES exam_attempts_v2 (organization_id,exam_id,division_id,id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
CREATE TABLE IF NOT EXISTS exam_presented_questions_v2 (
 organization_id BIGINT NOT NULL, exam_id BIGINT NOT NULL, division_id BIGINT NOT NULL, attempt_id BIGINT NOT NULL, id BIGINT NOT NULL,
 question_id BIGINT NOT NULL, sequence_no INT NOT NULL, status VARCHAR(32) NOT NULL,
 data JSON NOT NULL, data_hash CHAR(64) NOT NULL,
 PRIMARY KEY (organization_id,exam_id,division_id,attempt_id,id),
 UNIQUE KEY presented_sequence (organization_id,exam_id,division_id,attempt_id,sequence_no), CONSTRAINT exam_presented_questions_v2_parent FOREIGN KEY (organization_id,exam_id,division_id,attempt_id) REFERENCES exam_attempts_v2 (organization_id,exam_id,division_id,id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
CREATE TABLE IF NOT EXISTS exam_rounds_v2 (
 organization_id BIGINT NOT NULL, exam_id BIGINT NOT NULL, division_id BIGINT NOT NULL, attempt_id BIGINT NOT NULL, presented_id BIGINT NOT NULL, id BIGINT NOT NULL,
 round_no INT NOT NULL, status VARCHAR(32) NOT NULL,
 data JSON NOT NULL, data_hash CHAR(64) NOT NULL,
 PRIMARY KEY (organization_id,exam_id,division_id,attempt_id,presented_id,id),
 UNIQUE KEY round_number (organization_id,exam_id,division_id,attempt_id,presented_id,round_no), CONSTRAINT exam_rounds_v2_parent FOREIGN KEY (organization_id,exam_id,division_id,attempt_id,presented_id) REFERENCES exam_presented_questions_v2 (organization_id,exam_id,division_id,attempt_id,id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
CREATE TABLE IF NOT EXISTS exam_votes_v2 (
 organization_id BIGINT NOT NULL, exam_id BIGINT NOT NULL, division_id BIGINT NOT NULL, attempt_id BIGINT NOT NULL, presented_id BIGINT NOT NULL, round_id BIGINT NOT NULL, account_id BIGINT NOT NULL,
 value_half INT NOT NULL, voted_at DATETIME(6) NULL,
 data JSON NOT NULL, data_hash CHAR(64) NOT NULL,
 PRIMARY KEY (organization_id,exam_id,division_id,attempt_id,presented_id,round_id,account_id),
 CONSTRAINT vote_half_v2 CHECK (value_half IN (0,1,2)), CONSTRAINT exam_votes_v2_parent FOREIGN KEY (organization_id,exam_id,division_id,attempt_id,presented_id,round_id) REFERENCES exam_rounds_v2 (organization_id,exam_id,division_id,attempt_id,presented_id,id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
CREATE TABLE IF NOT EXISTS exam_question_usage_v2 (
 organization_id BIGINT NOT NULL, exam_id BIGINT NOT NULL, division_id BIGINT NOT NULL, attempt_id BIGINT NOT NULL, question_id BIGINT NOT NULL,

 data JSON NOT NULL, data_hash CHAR(64) NOT NULL,
 PRIMARY KEY (organization_id,exam_id,division_id,attempt_id,question_id),
 CONSTRAINT exam_question_usage_v2_parent FOREIGN KEY (organization_id,exam_id,division_id,attempt_id) REFERENCES exam_attempts_v2 (organization_id,exam_id,division_id,id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
CREATE TABLE IF NOT EXISTS exam_attempt_part_progress_v2 (
 organization_id BIGINT NOT NULL, exam_id BIGINT NOT NULL, division_id BIGINT NOT NULL, attempt_id BIGINT NOT NULL, part_id BIGINT NOT NULL,

 data JSON NOT NULL, data_hash CHAR(64) NOT NULL,
 PRIMARY KEY (organization_id,exam_id,division_id,attempt_id,part_id),
 CONSTRAINT exam_attempt_part_progress_v2_parent FOREIGN KEY (organization_id,exam_id,division_id,attempt_id) REFERENCES exam_attempts_v2 (organization_id,exam_id,division_id,id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
CREATE TABLE IF NOT EXISTS exam_attempt_results_v2 (
 organization_id BIGINT NOT NULL, exam_id BIGINT NOT NULL, division_id BIGINT NOT NULL, attempt_id BIGINT NOT NULL,

 data JSON NOT NULL, data_hash CHAR(64) NOT NULL,
 PRIMARY KEY (organization_id,exam_id,division_id,attempt_id),
 CONSTRAINT exam_attempt_results_v2_parent FOREIGN KEY (organization_id,exam_id,division_id,attempt_id) REFERENCES exam_attempts_v2 (organization_id,exam_id,division_id,id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
CREATE TABLE IF NOT EXISTS exam_appeals_v2 (
 organization_id BIGINT NOT NULL, exam_id BIGINT NOT NULL, division_id BIGINT NOT NULL, attempt_id BIGINT NOT NULL, id BIGINT NOT NULL,
 position_no INT NOT NULL,
 data JSON NOT NULL, data_hash CHAR(64) NOT NULL,
 PRIMARY KEY (organization_id,exam_id,division_id,attempt_id,id),
 CONSTRAINT exam_appeals_v2_parent FOREIGN KEY (organization_id,exam_id,division_id,attempt_id) REFERENCES exam_attempts_v2 (organization_id,exam_id,division_id,id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
CREATE TABLE IF NOT EXISTS exam_outside_results_v2 (
 organization_id BIGINT NOT NULL, exam_id BIGINT NOT NULL, division_id BIGINT NOT NULL, id BIGINT NOT NULL,
 student_account_id BIGINT NOT NULL, position_no INT NOT NULL,
 data JSON NOT NULL, data_hash CHAR(64) NOT NULL,
 PRIMARY KEY (organization_id,exam_id,division_id,id),
 KEY outside_student (organization_id,exam_id,division_id,student_account_id,id), CONSTRAINT exam_outside_results_v2_parent FOREIGN KEY (organization_id,exam_id,division_id) REFERENCES exam_placements_v2 (organization_id,exam_id,division_id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
