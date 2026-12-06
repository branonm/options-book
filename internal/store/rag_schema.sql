-- Item 7b: the retrieval index, beside the store's `doc` table. Run by the owner
-- (`ob rag migrate`), never by the server's user. The pgvector extension itself is
-- created by that command, in schema public, before this file runs. Every statement
-- is safe to run again: nothing here drops or rewrites data.
--
-- chunk      a passage of a source document, content-addressed by the sha256
--            internal/rag computes over everything that makes it that passage
--            (source, version, span, date, rule, heading, text).
-- embedding  a chunk's vector under one model. The key is (chunk, model), so a
--            second model adds rows and rewrites nothing. The vector column has no
--            fixed dimension: the model's choice of size is recorded in `dims`.
--
-- Both tables are derived from the corpus and rebuilt, never edited, and both refuse
-- UPDATE, DELETE and TRUNCATE for every user, the owner included. The triggers are
-- statement-level, so they refuse even a statement that matches no row.

CREATE TABLE IF NOT EXISTS chunk (
  sha256     text        PRIMARY KEY CHECK (sha256 ~ '^[0-9a-f]{64}$'),
  source     text        NOT NULL CHECK (source <> ''),
  kind       text        NOT NULL CHECK (kind <> ''),
  version    text        NOT NULL CHECK (version <> ''),
  start_byte integer     NOT NULL CHECK (start_byte >= 0),
  end_byte   integer     NOT NULL,
  start_line integer     NOT NULL CHECK (start_line >= 1),
  end_line   integer     NOT NULL,
  doc_date   text        NOT NULL DEFAULT '' CHECK (doc_date = '' OR doc_date ~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}$'),
  rule       text        NOT NULL DEFAULT '',
  heading    text        NOT NULL DEFAULT '',
  body       text        NOT NULL CHECK (body <> ''),
  created_at timestamptz NOT NULL DEFAULT now(),
  CHECK (end_byte > start_byte AND end_line >= start_line)
);

CREATE TABLE IF NOT EXISTS embedding (
  chunk_sha256 text        NOT NULL REFERENCES chunk (sha256),
  model        text        NOT NULL CHECK (model <> ''),
  dims         integer     NOT NULL CHECK (dims > 0),
  vec          vector      NOT NULL,
  created_at   timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (chunk_sha256, model),
  CHECK (vector_dims(vec) = dims)
);

CREATE OR REPLACE FUNCTION rag_refuse_change() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
  RAISE EXCEPTION '% is append-only: % is refused', TG_TABLE_NAME, TG_OP
    USING ERRCODE = 'insufficient_privilege';
END
$$;

CREATE OR REPLACE TRIGGER chunk_no_change
  BEFORE UPDATE OR DELETE OR TRUNCATE ON chunk
  FOR EACH STATEMENT EXECUTE FUNCTION rag_refuse_change();

CREATE OR REPLACE TRIGGER embedding_no_change
  BEFORE UPDATE OR DELETE OR TRUNCATE ON embedding
  FOR EACH STATEMENT EXECUTE FUNCTION rag_refuse_change();

-- source_body: the whole text of every source document that was indexed, one row
-- per (source, version), so a citation can be checked against its full original
-- (rag.Chunk.Check) whatever later happens to the bucket, the notes or the code
-- that made a check-in report. The sha256 column must be the sha256 of the body,
-- which the database checks itself. Same rules as the other two tables: create-only.
CREATE TABLE IF NOT EXISTS source_body (
  source     text        NOT NULL CHECK (source <> ''),
  version    text        NOT NULL CHECK (version <> ''),
  kind       text        NOT NULL CHECK (kind <> ''),
  doc_date   text        NOT NULL DEFAULT '' CHECK (doc_date = '' OR doc_date ~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}$'),
  sha256     text        NOT NULL CHECK (sha256 ~ '^[0-9a-f]{64}$'),
  body       text        NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (source, version),
  CHECK (encode(sha256(convert_to(body, 'UTF8')), 'hex') = sha256)
);

-- A chunk's source copy must be stored. (chunk exists from the first migration,
-- empty or not: adding the constraint is the one change to it.)
DO $$
BEGIN
  IF NOT EXISTS (SELECT FROM pg_constraint WHERE conname = 'chunk_source_fk' AND conrelid = 'chunk'::regclass) THEN
    ALTER TABLE chunk ADD CONSTRAINT chunk_source_fk
      FOREIGN KEY (source, version) REFERENCES source_body (source, version);
  END IF;
END
$$;

CREATE OR REPLACE TRIGGER source_body_no_change
  BEFORE UPDATE OR DELETE OR TRUNCATE ON source_body
  FOR EACH STATEMENT EXECUTE FUNCTION rag_refuse_change();
