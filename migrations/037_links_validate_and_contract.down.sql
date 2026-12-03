SET lock_timeout = '3s';

ALTER TABLE links ADD CONSTRAINT ck_links_code_format CHECK (code ~ '^[0-9A-Za-z]{8}$');
ALTER TABLE links ADD CONSTRAINT links_code_key UNIQUE (code);
