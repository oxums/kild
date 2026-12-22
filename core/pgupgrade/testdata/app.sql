-- One of everything an upgrade could lose. It has to run on every version from 12 on.
CREATE TABLE written (n int PRIMARY KEY);
CREATE SCHEMA "Sales" AUTHORIZATION "ow""n er";
GRANT USAGE ON SCHEMA "Sales" TO readers;
ALTER DEFAULT PRIVILEGES IN SCHEMA "Sales" GRANT SELECT ON TABLES TO readers;
CREATE TYPE mood AS ENUM ('sad', 'ok', 'happy');
CREATE DOMAIN positive AS int CHECK (VALUE > 0);
CREATE TYPE pair AS (a int, b text);
CREATE TYPE span AS RANGE (subtype = float8);
CREATE COLLATION german (provider = icu, locale = 'de');

-- Text that sorts differently in C libraries, in indexes of every kind.
CREATE TABLE "Sales".customers (
  id int GENERATED ALWAYS AS IDENTITY (START 1000), name text NOT NULL, low text GENERATED ALWAYS AS (lower(name)) STORED, m mood DEFAULT 'ok', p positive, q pair, s span,
  j jsonb, a numeric[], b bytea, at timestamptz DEFAULT '2024-02-29 12:00:00+00', f float8, icu text COLLATE german, CONSTRAINT nice CHECK (length(name) > 1), UNIQUE (name));
INSERT INTO "Sales".customers (name, p, q, s, j, a, b, f, icu)
SELECT (ARRAY['a-b', 'ab', 'a b', 'Aa', 'aa', 'Äpfel', 'apfel', 'Zebra', 'zebra', 'co-op', 'coop', 'ñandú', 'nandu', 'e''e', 'ee', '日本', '_x', 'x_', '10', '9'])[1 + g % 20] || ' ' || (ARRAY['-', '', '_', '.', 'É'])[1 + g % 5] || g,
  g, (g, 'it''s "' || g)::pair, span(0, g), jsonb_build_object('k', g, 'n', null), ARRAY[g / 3.0, 'NaN'], decode(md5(g::text), 'hex'),
  CASE g % 4 WHEN 0 THEN 'NaN'::float8 WHEN 1 THEN 'Infinity'::float8 WHEN 2 THEN 0.1::float8 + 0.2::float8 ELSE g / 7.0::float8 END, chr(228 + g % 20) || g
FROM generate_series(1, 5000) g;
UPDATE "Sales".customers SET j = jsonb_set(j, '{big}', to_jsonb(repeat(md5(id::text), 200))) WHERE id % 500 = 0;
DELETE FROM "Sales".customers WHERE id % 97 = 0;
ALTER TABLE "Sales".customers ADD gone int;
ALTER TABLE "Sales".customers DROP gone;
CREATE INDEX by_lower ON "Sales".customers (lower(name));
CREATE INDEX by_part ON "Sales".customers (id) WHERE name > 'b';
CREATE INDEX by_two ON "Sales".customers (icu, name DESC);
CREATE INDEX by_pair ON "Sales".customers (q);
CREATE INDEX by_j ON "Sales".customers USING gin (j);
ALTER TABLE "Sales".customers CLUSTER ON by_two;
ALTER TABLE "Sales".customers ALTER name SET STATISTICS 500;
CREATE STATISTICS linked ON name, icu FROM "Sales".customers;

CREATE TABLE events (at date, kind text, n int) PARTITION BY RANGE (at);
CREATE TABLE events_1 PARTITION OF events FOR VALUES FROM ('2024-01-01') TO ('2025-01-01');
CREATE TABLE events_rest PARTITION OF events DEFAULT;
CREATE INDEX ON events (kind);
INSERT INTO events SELECT '2024-06-01'::date + g, 'k' || g % 7, g FROM generate_series(1, 1000) g;
CREATE TABLE hashed (k text) PARTITION BY HASH (k);
CREATE TABLE hashed_0 PARTITION OF hashed FOR VALUES WITH (modulus 2, remainder 0);
CREATE TABLE hashed_1 PARTITION OF hashed FOR VALUES WITH (modulus 2, remainder 1);
INSERT INTO hashed SELECT 'h' || g FROM generate_series(1, 500) g;

CREATE TABLE parent (id int PRIMARY KEY);
CREATE TABLE child (x text) INHERITS (parent);
INSERT INTO parent VALUES (1);
INSERT INTO child VALUES (2, 'c');
CREATE TABLE orders (id serial PRIMARY KEY, parent int REFERENCES parent ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED);
INSERT INTO orders (parent) SELECT 1 FROM generate_series(1, 10);
ALTER TABLE orders SET (fillfactor = 70, autovacuum_enabled = off);
CREATE UNLOGGED TABLE scratch (x int);
INSERT INTO scratch VALUES (1);
CREATE UNLOGGED TABLE scratch_ids (id int GENERATED ALWAYS AS IDENTITY, x int);
INSERT INTO scratch_ids (x) VALUES (1), (2);
-- The order of jsonb values is that of the text in them.
CREATE TABLE tags (j jsonb UNIQUE);
INSERT INTO tags SELECT to_jsonb(name) FROM "Sales".customers;
CREATE TABLE nobody_may_read (x text);
CREATE SEQUENCE untouched START 5 INCREMENT 7 MAXVALUE 1000 CYCLE;
CREATE SEQUENCE used;
SELECT setval('used', 41, true);
SELECT setval('orders_id_seq', 900, false);

CREATE VIEW cheap WITH (security_barrier) AS SELECT id, name FROM "Sales".customers WHERE id < 1100;
CREATE MATERIALIZED VIEW summary AS SELECT kind, count(*) AS n FROM events GROUP BY kind;
CREATE UNIQUE INDEX ON summary (kind);
CREATE FUNCTION double(i int) RETURNS int LANGUAGE sql IMMUTABLE STRICT SECURITY DEFINER SET search_path = public AS 'SELECT i * 2';
REVOKE ALL ON FUNCTION double(int) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION double(int) TO readers;
CREATE FUNCTION touch() RETURNS trigger LANGUAGE plpgsql AS $f$ BEGIN NEW.parent := 1; RETURN NEW; END $f$;
CREATE TRIGGER touched BEFORE INSERT ON orders FOR EACH ROW EXECUTE FUNCTION touch();
CREATE TRIGGER off_one BEFORE UPDATE ON orders FOR EACH ROW EXECUTE FUNCTION touch();
ALTER TABLE orders DISABLE TRIGGER off_one;
CREATE PROCEDURE proc() LANGUAGE sql AS 'SELECT 1';
CREATE AGGREGATE total(int) (SFUNC = int4pl, STYPE = int);
CREATE OPERATOR === (LEFTARG = int, RIGHTARG = int, FUNCTION = int4eq);
CREATE FUNCTION mood_number(mood) RETURNS int LANGUAGE sql IMMUTABLE AS $f$ SELECT CASE $1 WHEN 'sad' THEN 1 WHEN 'ok' THEN 2 ELSE 3 END $f$;
CREATE CAST (mood AS int) WITH FUNCTION mood_number(mood);
CREATE TEXT SEARCH CONFIGURATION mine (COPY = english);

ALTER TABLE "Sales".customers ENABLE ROW LEVEL SECURITY;
CREATE POLICY own ON "Sales".customers FOR SELECT TO readers USING (id > 0);
GRANT SELECT (id, name) ON "Sales".customers TO old_way;
GRANT INSERT, SELECT ON orders TO bob WITH GRANT OPTION;
ALTER TABLE orders OWNER TO "ow""n er";
CREATE PUBLICATION pub FOR TABLE orders, events_1;
COMMENT ON TABLE orders IS 'theirs';
COMMENT ON COLUMN orders.id IS 'a number';
GRANT EXECUTE ON FUNCTION pg_ls_waldir() TO bob;

SELECT lo_create(77001);
SELECT lo_put(77001, 0, convert_to(repeat('large object ', 5000), 'UTF8'));
SELECT lo_create(77002);
SELECT lo_put(77002, 10000, '\x0102');
ALTER LARGE OBJECT 77001 OWNER TO "ow""n er";
GRANT SELECT ON LARGE OBJECT 77001 TO bob;
COMMENT ON LARGE OBJECT 77001 IS 'a photo';

CREATE SCHEMA kept;
CREATE EXTENSION hstore SCHEMA kept;
CREATE EXTENSION pg_trgm;
CREATE INDEX by_trgm ON "Sales".customers USING gin (name gin_trgm_ops);
CREATE EXTENSION postgres_fdw;
CREATE SERVER far FOREIGN DATA WRAPPER postgres_fdw OPTIONS (host '203.0.113.1', dbname 'x');
CREATE USER MAPPING FOR bob SERVER far OPTIONS (user 'u', password PW);
CREATE FOREIGN TABLE away (a int) SERVER far;

-- The last one: from here on it sees every change.
CREATE FUNCTION noticed() RETURNS event_trigger LANGUAGE plpgsql AS $f$ BEGIN END $f$;
CREATE EVENT TRIGGER watch ON ddl_command_end EXECUTE FUNCTION noticed();
ANALYZE;
