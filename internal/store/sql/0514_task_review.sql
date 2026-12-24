-- +migrate Up
CREATE TABLE IF NOT EXISTS task_review (
  id INT NOT NULL AUTO_INCREMENT,
  task_id INT NOT NULL,
  attempt INT NOT NULL,
  reviewer_id INT DEFAULT NULL,
  developer_id INT DEFAULT NULL,
  result VARCHAR(16) NOT NULL,
  revision VARCHAR(512) NOT NULL,
  report TEXT NOT NULL,
  feedback TEXT NOT NULL,
  decision_comment_id INT DEFAULT NULL,
  updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
  PRIMARY KEY (id),
  UNIQUE KEY uniq_task_review_attempt (task_id, attempt),
  KEY idx_task_review_updated (updated_at, id),
  CONSTRAINT fk_task_review_task FOREIGN KEY (task_id) REFERENCES task (id) ON DELETE CASCADE,
  CONSTRAINT fk_task_review_reviewer FOREIGN KEY (reviewer_id) REFERENCES admins (id) ON DELETE SET NULL,
  CONSTRAINT fk_task_review_developer FOREIGN KEY (developer_id) REFERENCES admins (id) ON DELETE SET NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

-- +migrate Down
DROP TABLE IF EXISTS task_review;
