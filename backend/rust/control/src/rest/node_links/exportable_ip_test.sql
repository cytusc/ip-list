CREATE TEMP TABLE available_node_ip_pool(ip inet);
CREATE TEMP TABLE cf_ip_pool(ip inet, available boolean);
CREATE TEMP TABLE ip_blacklist(ip inet);
CREATE FUNCTION pg_temp.exportable(text) RETURNS boolean LANGUAGE sql AS $gate$
/* EXPORTABLE_IP */
$gate$;
DO $test$
BEGIN
  INSERT INTO available_node_ip_pool VALUES ('192.0.2.1'), ('192.0.2.3');
  INSERT INTO cf_ip_pool VALUES ('192.0.2.2', true), ('192.0.2.3', true), ('192.0.2.4', false);
  IF NOT pg_temp.exportable('192.0.2.1') OR NOT pg_temp.exportable('192.0.2.2')
     OR NOT pg_temp.exportable('192.0.2.3') OR pg_temp.exportable('192.0.2.4')
     OR pg_temp.exportable('192.0.2.5') THEN RAISE EXCEPTION 'eligibility before blacklist'; END IF;
  INSERT INTO ip_blacklist VALUES ('192.0.2.1'), ('192.0.2.2'), ('192.0.2.3');
  IF pg_temp.exportable('192.0.2.1') OR pg_temp.exportable('192.0.2.2')
     OR pg_temp.exportable('192.0.2.3') THEN RAISE EXCEPTION 'blacklist must veto every pool'; END IF;
  DELETE FROM ip_blacklist WHERE ip = '192.0.2.2';
  IF NOT pg_temp.exportable('192.0.2.2') OR pg_temp.exportable('192.0.2.1') OR pg_temp.exportable('192.0.2.3')
     THEN RAISE EXCEPTION 'only the explicitly unblocked IP may return'; END IF;
END $test$;
