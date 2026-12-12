-- Runs once, when the Postgres volume is first initialised.
-- Integration tests use their own database so they can truncate tables
-- freely without destroying demo data in the main database.
CREATE DATABASE gopaycore_test;
