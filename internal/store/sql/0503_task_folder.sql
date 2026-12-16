-- task_folder: library folders attached to a task card (C2). A folder is attached as a live link:
-- the card shows the folder, and what is inside it is whatever the folder holds now.
--
-- ADDITIVE ONLY: one new table, stable constraint names, no backfill. CREATE TABLE IF NOT EXISTS
-- makes a retry after an interrupted file safe.
--
-- Both foreign keys CASCADE. Deleting the card drops its folder links (as task_file does); deleting
-- the folder drops the link too, unlike task_file's RESTRICT: a folder is a container people tidy up,
-- and a task holding it must not make "delete folder" fail.
--
-- Written only by SetTaskFolders, never by UpdateTask: the card content is saved by full replace,
-- and a client that does not know folders would otherwise wipe them on every save.

-- +migrate Up

CREATE TABLE IF NOT EXISTS task_folder (
  id INT NOT NULL AUTO_INCREMENT,
  task_id INT NOT NULL,
  folder_id INT NOT NULL,
  display_order INT NOT NULL DEFAULT 0,
  PRIMARY KEY (id),
  UNIQUE KEY uniq_task_folder (task_id, folder_id),
  KEY idx_task_folder_folder (folder_id),
  CONSTRAINT fk_task_folder_task FOREIGN KEY (task_id) REFERENCES task (id) ON DELETE CASCADE,
  CONSTRAINT fk_task_folder_folder FOREIGN KEY (folder_id) REFERENCES library_folder (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT 'Library folders attached to a task';

-- +migrate Down
DROP TABLE IF EXISTS task_folder;
