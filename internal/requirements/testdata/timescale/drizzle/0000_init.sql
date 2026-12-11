CREATE TABLE "cards" ("id" serial PRIMARY KEY, "name" text NOT NULL);
-- CREATE EXTENSION commented_out;
CREATE EXTENSION IF NOT EXISTS "pg_trgm";
