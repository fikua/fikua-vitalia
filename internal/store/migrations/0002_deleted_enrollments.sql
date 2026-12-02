-- Ids of enrolments deleted together with their physician. A late webhook for
-- one of them is ignored: the processor must not adopt it and create the
-- physician again. Only ids are kept, no personal data.
CREATE TABLE IF NOT EXISTS deleted_enrollments (
  id         TEXT PRIMARY KEY,
  deleted_at TEXT NOT NULL
);
