-- The state of large files, version 1. The statements name no schema: whoever runs them sets search_path to it first.
-- Names have the collation "C", byte by byte, as atoom.id/blob/copies compares them.

CREATE TABLE versions (
  version integer PRIMARY KEY,
  applied_at timestamptz NOT NULL DEFAULT now()
);

-- One row, only to be locked: FOR SHARE by whoever makes a mark for each store, FOR UPDATE by whoever adds a store.
CREATE TABLE gate (id smallint PRIMARY KEY CHECK (id = 1));
INSERT INTO gate VALUES (1);

CREATE TABLE stores (
  name text COLLATE "C" PRIMARY KEY CHECK (octet_length(name) BETWEEN 1 AND 63),
  -- how far AddStore came with older files, and when it ended
  filled_to text COLLATE "C" NOT NULL DEFAULT '',
  filled_at timestamptz,
  -- where the listing of the store came to, and what it counted on the way
  position text NOT NULL DEFAULT '',
  unknown bigint NOT NULL DEFAULT 0
);

CREATE TABLE files (
  name text COLLATE "C" PRIMARY KEY CHECK (octet_length(name) BETWEEN 1 AND 1024),
  state text NOT NULL CHECK (state IN ('reserved', 'recorded')),
  reserved_at timestamptz,
  recorded_at timestamptz,
  size bigint NOT NULL CHECK (size >= 0),
  sha256 bytea NOT NULL CHECK (octet_length(sha256) = 32),
  piece_bytes bigint NOT NULL CHECK (piece_bytes >= 0),
  pieces bytea NOT NULL, -- 32 octets a piece, joined; empty: recorded without
  CHECK ((state = 'recorded') = (recorded_at IS NOT NULL)),
  CHECK (state = 'recorded' OR reserved_at IS NOT NULL),
  CHECK (octet_length(pieces) = 0 OR (size > 0 AND piece_bytes > 0 AND octet_length(pieces) = 32 * ((size - 1) / piece_bytes + 1)))
);
CREATE INDEX files_reserved ON files (reserved_at, name) WHERE state = 'reserved';

-- One row for each recorded file and each store, made with the record: put_at NULL is "not there yet".
CREATE TABLE marks (
  name text COLLATE "C" NOT NULL REFERENCES files (name),
  store text COLLATE "C" NOT NULL REFERENCES stores (name),
  recorded_at timestamptz NOT NULL, -- that of the file, for the index
  put_at timestamptz,
  found_at timestamptz,
  bad boolean NOT NULL DEFAULT false,
  missing boolean NOT NULL DEFAULT false,
  read_from timestamptz NOT NULL DEFAULT '-infinity', -- from when the time to the next reading counts
  look boolean NOT NULL DEFAULT false,                -- somebody saw it fail: read it soon
  rev bigint NOT NULL DEFAULT 0,                      -- raised by each change
  delete_id uuid,                                     -- a delete that was sent and has no answer
  delete_at timestamptz,
  PRIMARY KEY (name, store),
  CHECK (bad OR NOT missing),
  CHECK ((delete_id IS NULL) = (delete_at IS NULL)),
  CHECK (put_at IS NOT NULL OR (found_at IS NULL AND NOT bad AND NOT look AND delete_at IS NULL))
);
CREATE INDEX marks_open ON marks (store, recorded_at, name) WHERE put_at IS NULL OR bad OR look;
CREATE INDEX marks_due ON marks (store, read_from, name) WHERE put_at IS NOT NULL AND NOT bad;
