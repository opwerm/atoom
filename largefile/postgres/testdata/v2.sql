-- The tables as version 2 made them, with rows in every state. Never change the tables here: a later version adds a file of its own.

CREATE TABLE versions (version integer PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now());
CREATE TABLE gate (id smallint PRIMARY KEY CHECK (id = 1)); INSERT INTO gate VALUES (1);
CREATE TABLE stores (
  name text COLLATE "C" PRIMARY KEY CHECK (octet_length(name) BETWEEN 1 AND 63),
  filled_to text COLLATE "C" NOT NULL DEFAULT '', filled_at timestamptz,
  position text NOT NULL DEFAULT '', unknown bigint NOT NULL DEFAULT 0
);
CREATE TABLE files (
  name text COLLATE "C" PRIMARY KEY CHECK (octet_length(name) BETWEEN 1 AND 1024),
  state text NOT NULL CHECK (state IN ('reserved', 'recorded')), reserved_at timestamptz, recorded_at timestamptz,
  size bigint NOT NULL CHECK (size >= 0), sha256 bytea NOT NULL CHECK (octet_length(sha256) = 32),
  piece_bytes bigint NOT NULL CHECK (piece_bytes >= 0), pieces bytea NOT NULL,
  CHECK ((state = 'recorded') = (recorded_at IS NOT NULL)), CHECK (state = 'recorded' OR reserved_at IS NOT NULL),
  CHECK (octet_length(pieces) = 0 OR (size > 0 AND piece_bytes > 0 AND octet_length(pieces) = 32 * ((size - 1) / piece_bytes + 1)))
);
CREATE INDEX files_reserved ON files (reserved_at, name) WHERE state = 'reserved';
CREATE TABLE marks (
  name text COLLATE "C" NOT NULL REFERENCES files (name), store text COLLATE "C" NOT NULL REFERENCES stores (name),
  recorded_at timestamptz NOT NULL,
  put_at timestamptz, found_at timestamptz, bad boolean NOT NULL DEFAULT false, missing boolean NOT NULL DEFAULT false,
  read_from timestamptz NOT NULL DEFAULT '-infinity',
  look boolean NOT NULL DEFAULT false, rev bigint NOT NULL DEFAULT 0,
  delete_id uuid, delete_at timestamptz,
  PRIMARY KEY (name, store), CHECK (bad OR NOT missing), CHECK ((delete_id IS NULL) = (delete_at IS NULL)),
  CHECK (put_at IS NOT NULL OR (found_at IS NULL AND NOT bad AND NOT look AND delete_at IS NULL))
);
CREATE INDEX marks_open ON marks (store, recorded_at, name) WHERE put_at IS NULL OR bad OR look;
CREATE INDEX marks_due ON marks (store, read_from, name) WHERE put_at IS NOT NULL AND NOT bad;
ALTER TABLE files
  ADD COLUMN upload_store text COLLATE "C",
  ADD COLUMN upload_token bytea,
  ADD CONSTRAINT files_upload CHECK ((upload_store IS NULL) = (upload_token IS NULL) AND octet_length(upload_token) <= 2048);

INSERT INTO versions (version) VALUES (1), (2);
-- house is filled, with a listing on its way; vault was being filled when its process ended.
INSERT INTO stores VALUES ('house', 'recorded/unread', '2026-01-02', 'page-2', 3), ('vault', 'recorded/bad', NULL, '', 0);
INSERT INTO files VALUES
  ('reserved/old', 'reserved', '2025-01-01', NULL, 6, decode(repeat('01', 32), 'hex'), 4, decode(repeat('02', 64), 'hex'),
    'house', '\x0a0b'),
  ('reserved/new', 'reserved', '2026-01-01', NULL, 0, decode(repeat('03', 32), 'hex'), 4, '', NULL, NULL),
  ('recorded/unread', 'recorded', '2026-01-01', '2026-01-01 00:00:01', 1, decode(repeat('04', 32), 'hex'), 0, '', NULL, NULL),
  ('recorded/found', 'recorded', NULL, '2026-01-01 00:00:02', 4, decode(repeat('05', 32), 'hex'), 4, decode(repeat('06', 32), 'hex'),
    NULL, NULL),
  ('recorded/bad', 'recorded', NULL, '2026-01-01 00:00:03', 1, decode(repeat('07', 32), 'hex'), 0, '', NULL, NULL),
  ('recorded/missing', 'recorded', NULL, '2026-01-01 00:00:04', 1, decode(repeat('08', 32), 'hex'), 0, '', NULL, NULL),
  ('recorded/look', 'recorded', NULL, '2026-01-01 00:00:05', 1, decode(repeat('09', 32), 'hex'), 0, '', NULL, NULL);
INSERT INTO marks (name, store, recorded_at, put_at, found_at, bad, missing, read_from, look, rev, delete_id, delete_at) VALUES
  ('recorded/unread', 'house', '2026-01-01 00:00:01', '2026-01-02', NULL, false, false, '-infinity', false, 0, NULL, NULL),
  ('recorded/found', 'house', '2026-01-01 00:00:02', '2026-01-02', '2026-01-03', false, false, '2026-01-03', false, 1, NULL, NULL),
  ('recorded/bad', 'house', '2026-01-01 00:00:03', '2026-01-02', NULL, true, false, '-infinity', false, 2,
    '00000000-0000-0000-0000-000000000001', '2026-01-04'),
  ('recorded/missing', 'house', '2026-01-01 00:00:04', '2026-01-02', NULL, true, true, '-infinity', false, 1, NULL, NULL),
  ('recorded/look', 'house', '2026-01-01 00:00:05', '2026-01-02', '2026-01-05', false, false, '2026-01-05', true, 3, NULL, NULL),
  ('recorded/bad', 'vault', '2026-01-01 00:00:03', NULL, NULL, false, false, '-infinity', false, 0, NULL, NULL);
