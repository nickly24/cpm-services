-- Independent student decks and immutable submission snapshots. Do not rewrite
-- organization-wide themes, test/exam references or existing progress.
CREATE TABLE IF NOT EXISTS cards_decks_v1 (
 id BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY,
 organization_id BIGINT NOT NULL, division_id BIGINT NOT NULL, account_id INT NOT NULL,
 source_id BIGINT NULL, latest_id BIGINT NULL,
 state ENUM('private','pending','live','revise','closed') NOT NULL,
 revision BIGINT NOT NULL DEFAULT 1, direction_id INT NOT NULL DEFAULT 0,
 name VARCHAR(160) NOT NULL, wall VARCHAR(24) NOT NULL, items JSON NOT NULL,
 fingerprints JSON NOT NULL, sequence_no INT NOT NULL,
 sender VARCHAR(160) NOT NULL DEFAULT '', signed_by_author BOOLEAN NOT NULL DEFAULT FALSE,
 reason VARCHAR(1500) NOT NULL DEFAULT '', reviewer_id INT NULL,
 created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP, decided_at TIMESTAMP NULL,
 INDEX deck_owner(organization_id,division_id,account_id,state,id),
 INDEX deck_queue(organization_id,division_id,state,id),
 INDEX deck_origin(organization_id,division_id,source_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
