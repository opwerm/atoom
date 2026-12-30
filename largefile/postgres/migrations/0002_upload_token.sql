-- Version 2: the token of an upload in pieces, in the reserved row (record 0093, section 4). It is that of one store, and is
-- cleared when the file is recorded.

ALTER TABLE files
  ADD COLUMN upload_store text COLLATE "C",
  ADD COLUMN upload_token bytea,
  ADD CONSTRAINT files_upload CHECK ((upload_store IS NULL) = (upload_token IS NULL) AND octet_length(upload_token) <= 2048);
