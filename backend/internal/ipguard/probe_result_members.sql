-- Evaluate the feed's three sources for this batch's distinct keys; the
-- potentially repeated measurement rows stay in 'received' for the insert.
WITH keys AS MATERIALIZED (SELECT array_agg(DISTINCT ip) AS ips FROM received)
SELECT pool.ip FROM (
    SELECT ip FROM cf_ip_pool WHERE available AND ip=ANY((SELECT ips FROM keys)::inet[])
    UNION
    SELECT ip FROM available_node_ip_pool WHERE ip=ANY((SELECT ips FROM keys)::inet[])
    UNION
    SELECT ip FROM shared_node_ip_pool WHERE available AND ip=ANY((SELECT ips FROM keys)::inet[])
) pool
WHERE family(pool.ip)=4 AND NOT EXISTS (SELECT 1 FROM ip_blacklist b WHERE b.ip=pool.ip)
