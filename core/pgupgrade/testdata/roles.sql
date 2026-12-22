-- What belongs to the whole server. live_test.go puts a quoted password in place of PW.
CREATE ROLE "ow""n er" LOGIN PASSWORD PW CREATEDB CONNECTION LIMIT 77 VALID UNTIL '2100-01-01 00:00:00+00';
SET password_encryption = md5;
CREATE ROLE old_way LOGIN PASSWORD PW;
RESET password_encryption;
CREATE ROLE readers NOLOGIN;
CREATE ROLE bob LOGIN PASSWORD PW;
GRANT readers TO bob WITH ADMIN OPTION;
GRANT pg_monitor TO readers;
-- Until 15 a dump says who granted this, and since 16 that role would need the right to.
CREATE ROLE boss SUPERUSER LOGIN PASSWORD PW;
SET ROLE boss;
GRANT readers TO old_way;
RESET ROLE;
ALTER ROLE bob SET work_mem = '7MB';
ALTER ROLE bob SET default_transaction_read_only = on;
COMMENT ON ROLE bob IS 'only reads';
CREATE DATABASE app OWNER "ow""n er" TEMPLATE template0;
CREATE DATABASE "we ird'DB" TEMPLATE template0 ENCODING 'UTF8' LC_COLLATE 'C' LC_CTYPE 'C';
REVOKE CONNECT ON DATABASE app FROM PUBLIC;
GRANT CONNECT ON DATABASE app TO readers, old_way;
ALTER DATABASE app SET timezone = 'Europe/Rome';
ALTER ROLE "ow""n er" IN DATABASE app SET statement_timeout = '1h';
COMMENT ON DATABASE app IS 'the shop';
ALTER DATABASE app CONNECTION LIMIT 88;
ALTER SYSTEM SET work_mem = '9MB';
ALTER SYSTEM SET log_line_prefix = 'it''s %m ';
SELECT pg_reload_conf();
