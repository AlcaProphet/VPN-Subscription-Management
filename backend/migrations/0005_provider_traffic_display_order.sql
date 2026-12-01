-- 只在升级时以旧行号还原管理端的可见顺序。
ALTER TABLE provider_traffic_hosts ADD COLUMN display_order INTEGER NOT NULL DEFAULT 1
    CHECK (typeof(display_order) = 'integer' AND display_order >= 1);

WITH ranked_hosts AS (
    SELECT id, ROW_NUMBER() OVER (PARTITION BY settings_id, provider ORDER BY rowid) AS position
    FROM provider_traffic_hosts
)
UPDATE provider_traffic_hosts AS h SET display_order = ranked_hosts.position
FROM ranked_hosts WHERE ranked_hosts.id = h.id;

ALTER TABLE provider_traffic_accounts ADD COLUMN display_order INTEGER NOT NULL DEFAULT 1
    CHECK (typeof(display_order) = 'integer' AND display_order >= 1);

-- 旧管理端先投影未绑定账号，再按每个账号的最早关联主机首次出现的位置投影。
WITH first_hosts AS (
    SELECT account_id, MIN(rowid) AS first_host
    FROM provider_traffic_hosts WHERE account_id IS NOT NULL GROUP BY account_id
), ranked_accounts AS (
    SELECT a.id, ROW_NUMBER() OVER (
        PARTITION BY a.settings_id, a.provider ORDER BY h.first_host, a.rowid
    ) AS position
    FROM provider_traffic_accounts a LEFT JOIN first_hosts h ON h.account_id = a.id
)
UPDATE provider_traffic_accounts AS a SET display_order = ranked_accounts.position
FROM ranked_accounts WHERE ranked_accounts.id = a.id;
