-- Runs once, on the first start of the db container with an empty volume.
-- The migrate service adds the notes and worker_heartbeat tables.
CREATE EXTENSION IF NOT EXISTS pgcrypto;

CREATE TABLE items (
    id    serial PRIMARY KEY,
    name  text  NOT NULL,
    token uuid  NOT NULL DEFAULT gen_random_uuid(),  -- pgcrypto-era random values, copied as data
    body  text  NOT NULL,
    sha   bytea NOT NULL                             -- pgcrypto's digest()
);

-- 50,000 rows (about 15 MB on disk): big enough that the dump is real work,
-- small enough for the five-minute import target.
INSERT INTO items (name, body, sha)
SELECT 'item ' || g, repeat(md5(g::text), 3), digest(repeat(md5(g::text), 3), 'sha256')
FROM generate_series(1, 50000) AS g;
