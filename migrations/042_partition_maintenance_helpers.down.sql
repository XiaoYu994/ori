SET lock_timeout = '3s';

DROP FUNCTION IF EXISTS ori_drop_monthly_partition(TEXT, INT, INT);
DROP FUNCTION IF EXISTS ori_ensure_monthly_partition(TEXT, INT, INT);
