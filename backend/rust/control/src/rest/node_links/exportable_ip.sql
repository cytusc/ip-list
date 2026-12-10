SELECT NOT EXISTS (SELECT 1 FROM ip_blacklist WHERE ip = $1::text::inet)
   AND (EXISTS (SELECT 1 FROM available_node_ip_pool WHERE ip = $1::text::inet)
        OR EXISTS (SELECT 1 FROM cf_ip_pool WHERE ip = $1::text::inet AND available))
