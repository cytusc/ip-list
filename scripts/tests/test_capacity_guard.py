"""Capacity/ordering regression tests. Synthetic files and processes only; no live PostgreSQL or services."""
import importlib.util
from io import BytesIO
import os
from pathlib import Path
import subprocess
import sys
import tarfile
import tempfile
import unittest
from unittest.mock import patch

from test_release_layout import bash_exe

SCRIPTS = Path(__file__).resolve().parents[1]
spec = importlib.util.spec_from_file_location("capacity_guard", SCRIPTS / "capacity_guard.py")
guard = importlib.util.module_from_spec(spec)
spec.loader.exec_module(guard)
M = guard.MIB
CFG = {**{k: v[0] for k, v in guard.MINIMUMS.items()}, "RESERVE_MIB": 64, "RESERVE_PERCENT": 1,
       "RESERVE_INODES": 16, "DUMP_PERCENT": 100, "REWRITE_PERCENT": 100, "WAL_PERCENT": 100}


class CapacityTests(unittest.TestCase):
    def test_same_mount_adds_stages_but_deduplicates_aliases(self):
        meta = dict(db_bytes=128*M, rel_bytes=32*M, history_bytes=M,
                    storage=["data", "indexes", "temp"], wal="wal")
        charges = guard.db_charges(meta, "backup", "backup", CFG)
        s = guard.Space(1, 1200*M, 500*M, 1024, 4096)
        totals = guard.check(charges, CFG, lambda _: s, report=False)
        # backup 192 + new tables/index work 96 + WAL 96, then separate safety reserve 64
        self.assertEqual(totals[1][3], 384*M)
        with self.assertRaisesRegex(guard.Refused, "insufficient free space"):
            guard.check(charges, CFG, lambda _: s._replace(free=448*M-1), report=False)
        guard.check(charges, CFG, lambda _: s._replace(free=448*M), report=False)

    def test_separate_wal_backup_tablespace_and_temp_each_block(self):
        meta = dict(db_bytes=128*M, rel_bytes=16*M, history_bytes=M, storage=["data","indexes","temp"], wal="wal")
        paths = ["data","indexes","temp","wal","dump"]
        charges = guard.db_charges(meta, "deploy", "dump", CFG)
        for low in paths:
            with self.subTest(target=low), self.assertRaises(guard.Refused):
                guard.check(charges, CFG, lambda p: guard.Space(paths.index(p), 1000*M, 70*M if p==low else 800*M,
                                                                 5000, 4096), report=False)

    def test_inode_and_percent_reserves_no_blind_floor(self):
        space = guard.Space(5, 10000*M, 90*M, 14, 4096)
        c = [("staging", ["out"], M, 4)]
        with self.assertRaisesRegex(guard.Refused, "space"):
            guard.check(c,CFG,lambda _: space,report=False)
        with self.assertRaisesRegex(guard.Refused, "inodes"):
            guard.check(c,CFG,lambda _: space._replace(free=500*M),report=False)

    def test_ci_checks_dist_and_staging_before_copy_even_when_shared(self):
        with tempfile.TemporaryDirectory() as temp:
            p = Path(temp)/"asset"; p.write_bytes(b"small fixture")
            room = guard.Space(1,1000*M,95*M,1000,4096)
            charges = guard.package_charges([p],"stage","dist",lambda _:room)
            with self.assertRaisesRegex(guard.Refused,"insufficient free space"):
                guard.check(charges,CFG,lambda _:room,report=False)
            guard.check(charges,CFG,lambda path: room._replace(dev=1 if path=="stage" else 2),report=False)

    def test_uncompressed_archive_and_file_rounding_drive_budget(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            archive = root / "release.tgz"
            with tarfile.open(archive,"w:gz") as tar:
                item = tarfile.TarInfo("out/static.js"); item.size = 4*M
                tar.addfile(item, BytesIO(bytes(item.size)))
            c = guard.archive_charge(archive, root, lambda _: guard.Space(1, 1000*M,800*M,1000,4096))
            self.assertLess(archive.stat().st_size, 10*1024)
            self.assertGreater(c[2], 4*M)
            self.assertGreater(c[3], 1)

    def test_database_verification_fails_closed_before_remote_contact(self):
        for uri in ("postgres://foo@192.0.2.12/app", "postgres://foo@127.0.0.1/app?hostaddr=192.0.2.1",
                    "postgres://foo@127.0.0.1/app?host=/elsewhere"):
            with self.subTest(uri=uri), patch.dict(os.environ, {"DATABASE_URL":uri}), patch.object(subprocess,"Popen") as popen:
                with self.assertRaises(guard.Refused):
                    with guard.verified_connection(True): pass
                popen.assert_not_called()
        with patch.dict(os.environ, {"PGHOST":"external.test","PGDATABASE":"a"},clear=True), self.assertRaises(guard.Refused):
            with guard.verified_connection(False): pass

    def test_mismatched_database_session_aborts_without_dump_target(self):
        with patch.dict(os.environ, {"DATABASE_URL":"postgres://user:private@127.0.0.1:55432/fixture"}), \
             patch.object(subprocess,"Popen") as popen, patch.object(guard,"query",return_value="f"), patch.object(guard.time,"sleep"):
            child=popen.return_value.__enter__.return_value
            child.poll.return_value=None
            with self.assertRaisesRegex(guard.Refused,"do not match"):
                with guard.verified_connection(True): pass
            self.assertNotIn("private",str(popen.call_args.args))

    def test_metadata_uses_the_postgresql_host_not_its_cidr_text(self):
        # inet::text is an address *with* /32 or /128; HOST(inet) returns just the host or NULL on Unix.
        for reported in ("127.0.0.1", "::1", None):
            with self.subTest(reported=reported), patch.object(guard, "query") as query, patch.object(guard, "locate") as locate:
                import json
                def pg17(sql, env, prefix, conn):
                    self.assertIn("host(inet_server_addr())", sql)
                    self.assertNotIn("inet_server_addr()::text", sql)
                    return json.dumps({"ip": reported})
                query.side_effect = pg17
                guard.metadata({}, [], [], None)
                locate.assert_called_once_with({"ip": reported})
        for remote in ("192.0.2.1", "2001:db8::1"):
            with self.assertRaisesRegex(guard.Refused, "nonlocal"):
                guard.locate({"ip": remote})

    def test_local_cluster_proof_and_actual_relation_dirs(self):
        with tempfile.TemporaryDirectory() as temp:
            d=Path(temp).resolve(); pg=d/"data"; proc=d/"proc"; spaces=d/"tablespace"
            for p in (pg/"pg_wal",pg/"base"/"42",spaces/"PG_17_x"/"pgsql_tmp",proc/"31"/"cwd"):
                p.mkdir(parents=True)
            (pg/"postmaster.pid").write_text(f"31\n{pg}\n12345\n5432\n")
            m=dict(data=str(pg),ip=None,started=12345,port="5432",oid="42",spaces=[str(spaces)],dirs=["base/42"])
            original=Path.resolve
            def resolve(p,*a,**kw):
                return pg if p==proc/"31"/"cwd" else original(p,*a,**kw)
            with patch.object(Path,"resolve",resolve):
                out=guard.locate(m,proc)
                self.assertIn(spaces/"PG_17_x"/"pgsql_tmp",out["storage"])
                self.assertEqual(out["wal"],pg/"pg_wal")
                m["started"]=1024
                with self.assertRaisesRegex(guard.Refused,"live cluster"): guard.locate(m,proc)
            with self.assertRaises(OSError): guard.locate({**m,"data":str(d/"absent")},proc)

    def test_backup_stream_refuses_before_open_and_rechecks(self):
        class Stdin:
            buffer=BytesIO(b"fixture bytes")
        with tempfile.TemporaryDirectory() as temp:
            dest=Path(temp)/"backup.partial"
            with patch.object(guard,"check",side_effect=guard.Refused("low")):
                with self.assertRaises(guard.Refused): guard.stream_to(dest,100,CFG)
            self.assertFalse(dest.exists())
            with patch.object(guard.sys,"stdin",Stdin), patch.object(guard,"check",side_effect=[{},guard.Refused("fell")]):
                with self.assertRaises(guard.Refused): guard.stream_to(dest,100,CFG)
            self.assertEqual(dest.read_bytes(),b"")
            dest.write_bytes(b"keep")
            with patch.object(guard,"check",return_value={}):
                with self.assertRaises(FileExistsError): guard.stream_to(dest,100,CFG)
            self.assertEqual(dest.read_bytes(),b"keep")

    def test_missing_or_invalid_size_refuses(self):
        meta=dict(db_bytes=0,rel_bytes=0,history_bytes=0,storage=["data"],wal="wal")
        with self.assertRaises(guard.Refused):
            guard.db_charges(meta,"deploy","backups",CFG)
        with self.assertRaises(guard.Refused):
            guard.db_charges({**meta,"db_bytes":1},"full",None,CFG)


@unittest.skipUnless(bash_exe(),"requires Bash")
class ShellOrderingTests(unittest.TestCase):
    def test_full_daily_script_never_calls_a_denied_writer(self):
        with tempfile.TemporaryDirectory() as temp:
            root=Path(temp); (root/"bin").mkdir()
            script=root/"daily-maintenance.sh"
            script.write_bytes((SCRIPTS/"daily-maintenance.sh").read_bytes().replace(b"\r\n",b"\n"))
            (root/"lock.fixture").touch()
            (root/"capacity_guard.py").write_text("""import os,sys
with open('trace','a') as f: print('GUARD '+ ' '.join(sys.argv[1:3]),file=f)
if sys.argv[1]=='lock-dir': print('lock.fixture')
elif sys.argv[1]=='database':
    if sys.argv[2]==os.environ['FAIL_PHASE']: sys.exit(1)
    if sys.argv[2]=='backup': print(32768)
elif sys.argv[1]=='dump-stream':
    with open(sys.argv[2],'xb') as f: f.write(sys.stdin.buffer.read())
""")
            cmds={
                "flock":"exit 0",
                "psql":"""if [[ "$*" == *" -c "* ]]; then echo "SQL $*" >> trace; exit 0; fi
sql=$(cat); if [[ "$sql" == *"SELECT c.relname"* ]]; then echo 'node_ip_pool'; else echo 'RETENTION' >> trace; fi""",
                "pg_dump":"echo DUMP >> trace; echo fixture",
                "pg_restore":"echo VERIFY >> trace",
            }
            for name,data in cmds.items():
                p=root/"bin"/name; p.write_bytes(("#!/usr/bin/env bash\n"+data+"\n").encode()); p.chmod(0o755)
            for i,phase in enumerate(("retention","backup","full","none")):
                (root/"trace").write_bytes(b"")
                dest=root/("backups"+str(i))
                env={**os.environ,"FAIL_PHASE":phase,"MAINTENANCE_BACKUP_DIR":str(dest),
                     "PATH":str(root/"bin")+os.pathsep+os.environ.get("PATH","")}
                run=subprocess.run([bash_exe(),"daily-maintenance.sh"],cwd=root,env=env,capture_output=True,
                                   timeout=30,text=True,errors="replace")
                trace=(root/"trace").read_text()
                with self.subTest(phase=phase):
                    self.assertEqual(run.returncode==0,phase=="none",trace+run.stderr)
                    self.assertEqual("RETENTION" in trace,phase!="retention")
                    self.assertEqual("DUMP" in trace,phase in ("full","none"))
                    self.assertEqual("VACUUM (FULL" in trace,phase=="none")
