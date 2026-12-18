-- Only current, successful cloud samples from the new engine qualify.
-- Storage uses MiB/s. The policy is strictly greater than 5,000,000 bytes/s.
SELECT s.ip
FROM available_ip_snapshot s
JOIN available_ip_speed_tests t ON t.ip = s.ip
WHERE family(s.ip) = 4
  AND t.measurement_engine = 'sing-box'
  AND t.success
  AND t.checked_at BETWEEN now() - interval '6 hours' AND now()
  AND t.speed_mib_s > (5000000.0 / 1048576)
  AND t.speed_mib_s < 'Infinity'::float8
  AND NOT EXISTS (SELECT 1 FROM ip_blacklist b WHERE b.ip = s.ip)
