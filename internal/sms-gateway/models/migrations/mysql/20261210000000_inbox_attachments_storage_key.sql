-- Inbox attachment external storage: nullable payload + storage key, with the
-- server-owned size backfill folded in (plan amendment A16iii: one migration
-- per feature while the branch is unreleased).
--
-- Backfill (plan amendments A15/A16): inline rows get the true byte length of
-- their payload (MySQL LENGTH on a BLOB is bytes); external legacy rows get
-- NULL - those rows exist only in dev/test, production rows predate external
-- storage and are all inline (A16ii), and SQL cannot Stat the bucket anyway.
-- The WHERE guards keep both statements idempotent - a re-run matches 0 rows.
-- +goose Up
-- +goose StatementBegin
ALTER TABLE `inbox_attachments`
MODIFY `data` LONGBLOB NULL;
-- +goose StatementEnd
-- +goose StatementBegin
ALTER TABLE `inbox_attachments`
ADD COLUMN `storage_key` VARCHAR(512) NULL
AFTER `data`;
-- +goose StatementEnd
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
-- Restores the pre-migration schema only. The size backfill this Up performed
-- is unrecoverable: the declared size values it overwrote or NULLed are not
-- stored anywhere.
-- +goose StatementBegin
ALTER TABLE `inbox_attachments` DROP COLUMN `storage_key`;
-- +goose StatementEnd
-- +goose StatementBegin
UPDATE `inbox_attachments`
SET `data` = ''
WHERE `data` IS NULL;
-- +goose StatementEnd
-- +goose StatementBegin
ALTER TABLE `inbox_attachments`
MODIFY `data` LONGBLOB NOT NULL;
-- +goose StatementEnd
