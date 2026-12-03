SET lock_timeout = '3s';

ALTER TABLE links
    DROP CONSTRAINT IF EXISTS ck_links_code_slug_format,
    DROP CONSTRAINT IF EXISTS ck_links_domain_id_positive,
    DROP COLUMN IF EXISTS domain_id;

DROP TABLE IF EXISTS domains;
