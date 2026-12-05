-- +migrate Up
-- A library folder shared like a file (folder-share lane, 05.12): «у папки должна быть возможность
-- зашарить ее так же как файл».
--
-- library_folder.access_level is team | link. `people` is not a folder level: it would hide the
-- folder inside the team, which is a visibility rule of its own. `link` opens the folder OUTSIDE the
-- panel through /api/fd/{token} only; inside the team it is exactly as visible as `team`.
--
-- library_folder_public_access is the twin of library_file_public_access (0317): the token carries
-- the epoch it was minted at, epoch + 1 kills every link issued so far, revoked_at turns the link off
-- when the folder leaves `link`. shared_by / shared_at answer «кто открыл» on the shared screen (a
-- folder has no access journal).
--
-- Additive and idempotent: the column is guarded, the table is CREATE IF NOT EXISTS. The FK cascades,
-- so deleting a folder drops its link row. Strings in single quotes only (ANSI_QUOTES).

SET @col := (SELECT COUNT(*) FROM information_schema.COLUMNS
    WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'library_folder' AND COLUMN_NAME = 'access_level');
SET @ddl := IF(@col = 0,
    'ALTER TABLE library_folder ADD COLUMN access_level ENUM(''team'', ''link'') NOT NULL DEFAULT ''team''',
    'SELECT 1');
PREPARE stmt FROM @ddl;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;

CREATE TABLE IF NOT EXISTS library_folder_public_access (
  folder_id INT NOT NULL PRIMARY KEY,
  epoch INT NOT NULL DEFAULT 1,
  expires_at TIMESTAMP NULL DEFAULT NULL,
  revoked_at TIMESTAMP NULL DEFAULT NULL,
  last_access_at TIMESTAMP NULL DEFAULT NULL,
  access_count BIGINT NOT NULL DEFAULT 0,
  shared_by VARCHAR(255) NOT NULL DEFAULT '',
  shared_at TIMESTAMP NULL DEFAULT NULL,
  created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
  updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
  CONSTRAINT fk_lfdpa_folder FOREIGN KEY (folder_id)
    REFERENCES library_folder (id) ON DELETE CASCADE
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4;

-- +migrate Down

DROP TABLE IF EXISTS library_folder_public_access;

SET @col := (SELECT COUNT(*) FROM information_schema.COLUMNS
    WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'library_folder' AND COLUMN_NAME = 'access_level');
SET @ddl := IF(@col = 1,
    'ALTER TABLE library_folder DROP COLUMN access_level',
    'SELECT 1');
PREPARE stmt FROM @ddl;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;
