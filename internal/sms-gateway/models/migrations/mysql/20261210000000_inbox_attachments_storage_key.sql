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
---
-- +goose Down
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