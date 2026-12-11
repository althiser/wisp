//go:build windows

package postgres

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf16"
)

func TestMaskAndParsePostgresURL(t *testing.T) {
	u := "postgres://alice:s3cr3t@10.0.0.5:5433/myapp?sslmode=require"
	masked := MaskPostgresURL(u)
	if strings.Contains(masked, "s3cr3t") {
		t.Fatalf("password leaked in masked URL: %s", masked)
	}
	if !strings.Contains(masked, "alice:") || !strings.Contains(masked, "10.0.0.5:5433/myapp") {
		t.Fatalf("unexpected masked URL: %s", masked)
	}

	host, port, user, pw, db, err := ParsePostgresURL(u)
	if err != nil {
		t.Fatal(err)
	}
	if host != "10.0.0.5" || port != 5433 || user != "alice" || pw != "s3cr3t" || db != "myapp" {
		t.Fatalf("parsed (%q,%d,%q,%q,%q)", host, port, user, pw, db)
	}

	if !looksDockerOnlyHost("db") || !looksDockerOnlyHost("postgres") || !looksDockerOnlyHost("host.docker.internal") {
		t.Error("expected docker-only hosts to be detected")
	}
	if looksDockerOnlyHost("localhost") || looksDockerOnlyHost("10.0.0.5") || looksDockerOnlyHost("db.example.com") {
		t.Error("expected reachable hosts not to be flagged as docker-only")
	}
}

func TestDetectDumpFormat(t *testing.T) {
	dir := t.TempDir()

	// Custom (-Fc)
	customPath := filepath.Join(dir, "app.dump")
	os.WriteFile(customPath, append([]byte("PGDMP"), make([]byte, 32)...), 0o600)
	if f, _, err := DetectDumpFormat(customPath); err != nil || f != FormatCustom {
		t.Fatalf("custom: got %q err %v", f, err)
	}

	// Plain SQL
	sqlPath := filepath.Join(dir, "app.sql")
	os.WriteFile(sqlPath, []byte("-- PostgreSQL database dump\nCREATE TABLE t (id int);\n"), 0o600)
	if f, _, err := DetectDumpFormat(sqlPath); err != nil || f != FormatPlain {
		t.Fatalf("plain: got %q err %v", f, err)
	}

	// Tar
	tarPath := filepath.Join(dir, "app.tar")
	hdr := make([]byte, 512)
	copy(hdr[257:], "ustar")
	os.WriteFile(tarPath, hdr, 0o600)
	if f, _, err := DetectDumpFormat(tarPath); err != nil || f != FormatTar {
		t.Fatalf("tar: got %q err %v", f, err)
	}

	// Directory
	dumpDir := filepath.Join(dir, "dumpdir")
	os.MkdirAll(dumpDir, 0o700)
	os.WriteFile(filepath.Join(dumpDir, "toc.dat"), []byte("PGDMP"), 0o600)
	if f, _, err := DetectDumpFormat(dumpDir); err != nil || f != FormatDirectory {
		t.Fatalf("dir: got %q err %v", f, err)
	}

	// Gzip-compressed plain SQL (.dump or .sql.gz)
	var gzBuf bytes.Buffer
	gw := gzip.NewWriter(&gzBuf)
	gw.Write([]byte("-- Dumped from database version 16.4\nCREATE TABLE t (id int);\n"))
	gw.Close()
	gzPath := filepath.Join(dir, "backup.dump")
	os.WriteFile(gzPath, gzBuf.Bytes(), 0o600)
	if f, _, err := DetectDumpFormat(gzPath); err != nil || f != FormatPlain {
		t.Fatalf("gzip plain: got %q err %v", f, err)
	}

	// Gzip-compressed custom (-Fc)
	gzBuf.Reset()
	gw = gzip.NewWriter(&gzBuf)
	gw.Write(append([]byte("PGDMP"), make([]byte, 32)...))
	gw.Close()
	gzCustomPath := filepath.Join(dir, "custom.dump.gz")
	os.WriteFile(gzCustomPath, gzBuf.Bytes(), 0o600)
	if f, _, err := DetectDumpFormat(gzCustomPath); err != nil || f != FormatCustom {
		t.Fatalf("gzip custom: got %q err %v", f, err)
	}

	// UTF-16LE SQL (PowerShell '>' redirection)
	u16 := utf16.Encode([]rune("-- Dumped from database version 17.0\nSELECT 1;\n"))
	var u16Buf bytes.Buffer
	u16Buf.Write([]byte{0xff, 0xfe})
	for _, v := range u16 {
		binary.Write(&u16Buf, binary.LittleEndian, v)
	}
	u16Path := filepath.Join(dir, "ps.sql")
	os.WriteFile(u16Path, u16Buf.Bytes(), 0o600)
	eff, f, _, cleanup, err := prepareDumpFile(u16Path)
	if err != nil || f != FormatPlain {
		t.Fatalf("utf16: got %q err %v", f, err)
	}
	content, _ := os.ReadFile(eff)
	cleanup()
	if !strings.Contains(string(content), "SELECT 1;") {
		t.Fatalf("utf16 decoded content: %q", string(content))
	}

	// Unknown binary rejected
	binPath := filepath.Join(dir, "random.bin")
	os.WriteFile(binPath, []byte{0x01, 0x02, 0x00, 0xff, 0xfe}, 0o600)
	if _, _, err := DetectDumpFormat(binPath); err == nil {
		t.Fatal("expected binary file to be rejected")
	}
}

func TestParseRestoreListAndPlainSQL(t *testing.T) {
	toc := `;
; Archive created at 2026-11-20 12:00:00 UTC
;     Dumped from database version: 16.4
;     Dumped by pg_dump version: 18.7
;
2; 3079 16385 EXTENSION - postgis
3; 3079 16386 EXTENSION - timescaledb
4; 3079 16387 EXTENSION - plpgsql
10; 1259 16400 TABLE public users postgres
`
	ver, maj, cnt, exts := ParseRestoreList(toc)
	if ver != "16.4" || maj != 16 || cnt != 4 {
		t.Fatalf("toc parsed (%q,%d,%d)", ver, maj, cnt)
	}
	if len(exts) != 2 || exts[0] != "postgis" || exts[1] != "timescaledb" {
		t.Fatalf("toc exts: %v", exts)
	}

	plain := `--
-- PostgreSQL database dump
-- Dumped from database version 17.2
--
CREATE EXTENSION IF NOT EXISTS "pg_trgm" WITH SCHEMA public;
CREATE EXTENSION vector;
CREATE EXTENSION IF NOT EXISTS plpgsql;
`
	ver, maj, exts = ParsePlainSQLHeader(strings.NewReader(plain))
	if ver != "17.2" || maj != 17 {
		t.Fatalf("plain parsed (%q,%d)", ver, maj)
	}
	if len(exts) != 2 || exts[0] != "pg_trgm" || exts[1] != "vector" {
		t.Fatalf("plain exts: %v", exts)
	}
}

func TestTimescaleMetadataVersionAndRestorePack(t *testing.T) {
	sqlOut := `
COPY _timescaledb_catalog.metadata (key, value, include_in_telemetry) FROM stdin;
exported_uuid	12345678-1234-1234-1234-1234567890ab	t
timescaledb_version	2.27.2	t
\.
`
	if got := ParseTimescaleMetadataVersion(sqlOut); got != "2.27.2" {
		t.Fatalf("ParseTimescaleMetadataVersion = %q, want 2.27.2", got)
	}

	p := Pack{
		Extension:   "timescaledb",
		Version:     "2.32.1",
		PreRestore:  []string{"CREATE EXTENSION IF NOT EXISTS timescaledb;", "SELECT timescaledb_pre_restore();"},
		PostRestore: []string{"SELECT timescaledb_post_restore();"},
	}
	adj := timescaleRestorePack(p, "2.27.2")
	if len(adj.PreRestore) != 2 || !strings.Contains(adj.PreRestore[0], "VERSION '2.27.2'") {
		t.Fatalf("PreRestore = %v", adj.PreRestore)
	}
	if len(adj.PostRestore) != 2 || !strings.Contains(adj.PostRestore[1], "UPDATE TO '2.32.1'") {
		t.Fatalf("PostRestore = %v", adj.PostRestore)
	}
	if got := pickBridgeMajor([]int{15, 16, 17}); got != 17 {
		t.Fatalf("pickBridgeMajor([15,16,17]) = %d, want 17", got)
	}
	if got := pickBridgeMajor([]int{12, 13}); got != 0 {
		t.Fatalf("pickBridgeMajor([12,13]) = %d, want 0", got)
	}
	// Intersection avoids picking PG 15 when target only supports PG 16-18.
	if got := pickCommonBridgeMajor([]int{15, 16}, []int{16, 17, 18}); got != 16 {
		t.Fatalf("pickCommonBridgeMajor = %d, want 16", got)
	}
	if got := pickCommonBridgeMajor([]int{15}, []int{16, 17, 18}); got != 0 {
		t.Fatalf("pickCommonBridgeMajor disjoint = %d, want 0", got)
	}
	// Stepping-stone planner bridges PG 15-only source into PG 18 via 2.27.2 (which has PG 15 and 18).
	rels := []ghRelease{
		{TagName: "2.32.1", Assets: []ghAsset{{Name: "timescaledb-postgresql-16-windows-amd64.zip"}, {Name: "timescaledb-postgresql-18-windows-amd64.zip"}}},
		{TagName: "2.27.2", Assets: []ghAsset{{Name: "timescaledb-postgresql-15-windows-amd64.zip"}, {Name: "timescaledb-postgresql-18-windows-amd64.zip"}}},
	}
	step, hop1, direct := pickSteppingStone(rels, []int{15}, 18, []int{16, 17, 18})
	if step != "2.27.2" || hop1 != 15 || !direct {
		t.Fatalf("pickSteppingStone = (%q, %d, %v), want (2.27.2, 15, true)", step, hop1, direct)
	}

	jobSQL := `
COPY _timescaledb_catalog.bgw_job (id, application_name, schedule_interval, max_runtime, max_retries, retry_period, proc_schema, proc_name, owner, scheduled, fixed_schedule, initial_start, hypertable_id, config, check_schema, check_name, timezone) FROM stdin;
1000	Columnstore Policy [1000]	12:00:00	00:00:00	-1	01:00:00	_timescaledb_functions	policy_compression	"MtgDeckManagerProdUser"	t	f	\N	1	{"hypertable_id": 1}	_timescaledb_functions	policy_compression_check	\N
1001	Telemetry	1 day	00:05:00	-1	00:05:00	_timescaledb_functions	policy_retention	postgres	t	f	\N	1	{}	_timescaledb_functions	policy_retention_check	\N
\.
`
	owners := ParseTimescaleJobOwners(jobSQL)
	if len(owners) != 1 || owners[0] != "MtgDeckManagerProdUser" {
		t.Fatalf("ParseTimescaleJobOwners = %v, want [MtgDeckManagerProdUser]", owners)
	}
}
