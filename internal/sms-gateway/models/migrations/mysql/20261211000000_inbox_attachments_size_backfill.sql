-- Server-owned attachment size backfill (plan amendment A15).
-- Inline rows get the true byte length of their payload (MySQL LENGTH on a
-- BLOB is bytes). External legacy rows get NULL: a device-declared size was
-- never server truth and SQL cannot Stat the bucket. The WHERE guards make
-- both statements idempotent - a re-run matches 0 rows.
-- +goose Up
-- +goose StatementBegin
UPDATE `inbox_attachments`
SET `size` = LENGTH(`data`)
WHERE `data` IS NOT NULL
  AND (
    `size` IS NULL
    OR `size` <> LENGTH(`data`)
  );
-- +goose StatementEnd
-- +goose StatementBegin
UPDATE `inbox_attachments`
SET `size` = NULL
WHERE `data` IS NULL
  AND `size` IS NOT NULL;
-- +goose StatementEnd
---
-- +goose Down
-- No-op: the declared size values this migration overwrote or NULLed are
-- unrecoverable (they were never server-computed truth).
-- +goose StatementBegin
SELECT 'down SQL query';
-- +goose StatementEnd