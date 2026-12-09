package engine

import (
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"simple-rdbms/parser"
)

const (
	indexQuery    = "SELECT id FROM notes WHERE id = 42;"
	fullScanQuery = "SELECT id FROM notes WHERE id = 42 AND id = 42;"
)

func TestIndexedSelectReadsFewerPages(t *testing.T) {
	db := openIndexTestDB(t, 64)
	run := func(sql string) (*Result, uint64) {
		t.Helper()
		before := db.store.ReadPageCount()
		result := executeIndexTestSQL(t, db, sql)
		return result, db.store.ReadPageCount() - before
	}

	want, full := run(fullScanQuery)
	cold, build := run(indexQuery)
	warm, indexed := run(indexQuery)
	if len(want.Rows) != 1 || !reflect.DeepEqual(cold, want) || !reflect.DeepEqual(warm, want) {
		t.Fatalf("検索結果が一致しない: 全件走査=%+v、初回=%+v、索引=%+v", want, cold, warm)
	}
	if full != 64 || build != full || indexed != 1 {
		t.Fatalf("ページ数が不正: 全件走査=%d、初回=%d、索引=%d", full, build, indexed)
	}
	absent, missing := run("SELECT id FROM notes WHERE id = 999;")
	absentScan, _ := run("SELECT id FROM notes WHERE id = 999 AND id = 999;")
	if !reflect.DeepEqual(absent, absentScan) || len(absent.Rows) != 0 || missing != 0 {
		t.Fatalf("存在しないID: 全件走査=%+v、索引=%+v、ページ数=%d", absentScan, absent, missing)
	}
	t.Logf("読み込みページ数: 全件走査=%d、初回=%d、索引=%d、存在しないID=%d", full, build, indexed, missing)
}

func TestIndexedSelectAfterInsertDeleteAndReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	db, err := OpenDatabase(path)
	if err != nil {
		t.Fatal(err)
	}
	executeIndexTestSQL(t, db, "CREATE TABLE notes (body TEXT, id INT);")
	executeIndexTestSQL(t, db, "INSERT INTO notes VALUES ('first', 42);")
	executeIndexTestSQL(t, db, "INSERT INTO notes VALUES ('second', 42);")
	check := func(db *Database, want ...string) {
		t.Helper()
		result := executeIndexTestSQL(t, db, "SELECT body FROM notes WHERE id = 42;")
		scanned := executeIndexTestSQL(t, db, "SELECT body FROM notes WHERE id = 42 AND id = 42;")
		if !reflect.DeepEqual(result, scanned) || len(result.Rows) != len(want) {
			t.Fatalf("検索結果が一致しない: 索引=%+v、全件走査=%+v、期待=%v", result, scanned, want)
		}
		for i, text := range want {
			if result.Rows[i][0].Text != text {
				t.Fatalf("結果の順序または値が不正: %+v、期待=%v", result, want)
			}
		}
	}
	check(db, "first", "second")
	check(db, "first", "second")
	executeIndexTestSQL(t, db, "DELETE FROM notes WHERE body = 'first';")
	check(db, "second")
	check(db, "second")
	executeIndexTestSQL(t, db, "INSERT INTO notes VALUES ('third', 42);")
	check(db, "second", "third")
	check(db, "second", "third")

	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenDatabase(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	check(reopened, "second", "third")
	check(reopened, "second", "third")
}

func TestIndexedSelectAfterUpdatesFromAnotherHandle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	reader, err := OpenDatabase(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reader.Close() })
	executeIndexTestSQL(t, reader, "CREATE TABLE notes (id INT, body TEXT);")
	body := strings.Repeat("x", 4500)
	executeIndexTestSQL(t, reader, fmt.Sprintf("INSERT INTO notes VALUES (1, '%s');", body))

	writer, err := OpenDatabase(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	check := func(step string, count int) {
		t.Helper()
		indexed := executeIndexTestSQL(t, reader, indexQuery)
		scanned := executeIndexTestSQL(t, reader, fullScanQuery)
		if !reflect.DeepEqual(indexed, scanned) || len(scanned.Rows) != count {
			t.Fatalf("%s: 索引=%+v、全件走査=%+v、期待=%d件", step, indexed, scanned, count)
		}
	}

	check("更新前", 0)
	executeIndexTestSQL(t, writer, "INSERT INTO notes VALUES (42, 'same page');")
	check("既存ページへの追加後", 1)
	executeIndexTestSQL(t, writer, fmt.Sprintf("INSERT INTO notes VALUES (42, '%s');", body))
	check("ページを増やす追加後", 2)
	executeIndexTestSQL(t, writer, "DELETE FROM notes WHERE id = 42;")
	check("削除後", 0)
}

func BenchmarkIDEquality(b *testing.B) {
	db := openIndexTestDB(b, 256)
	executeIndexTestSQL(b, db, indexQuery)
	b.Run("FullScan", func(b *testing.B) {
		benchmarkIndexQuery(b, db, fullScanQuery)
	})
	b.Run("WarmIndex", func(b *testing.B) {
		benchmarkIndexQuery(b, db, indexQuery)
	})
	b.Run("BuildIndex", func(b *testing.B) {
		table, err := db.GetTable("notes")
		if err != nil {
			b.Fatal(err)
		}
		statement, err := parse(indexQuery)
		if err != nil {
			b.Fatal(err)
		}
		for i := 0; i < b.N; i++ {
			table.idIndex = nil
			runIndexStatement(b, db, statement)
		}
	})
}

func benchmarkIndexQuery(b *testing.B, db *Database, sql string) {
	b.Helper()
	statement, err := parse(sql)
	if err != nil {
		b.Fatal(err)
	}
	for i := 0; i < b.N; i++ {
		runIndexStatement(b, db, statement)
	}
}

func openIndexTestDB(t testing.TB, pages int) *Database {
	t.Helper()
	db, err := OpenDatabase(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	executeIndexTestSQL(t, db, "CREATE TABLE notes (id INT, body TEXT);")
	// 1行が半ページを超えるため、1ページに1行入る。
	body := strings.Repeat("x", 4500)
	for id := range pages {
		executeIndexTestSQL(t, db, fmt.Sprintf("INSERT INTO notes VALUES (%d, '%s');", id, body))
	}
	return db
}

func executeIndexTestSQL(t testing.TB, db *Database, sql string) *Result {
	t.Helper()
	statement, err := parse(sql)
	if err != nil {
		t.Fatal(err)
	}
	return runIndexStatement(t, db, statement)
}

func runIndexStatement(t testing.TB, db *Database, statement parser.Node) *Result {
	t.Helper()
	result, err := Execute(db, statement)
	if err != nil {
		t.Fatal(err)
	}
	return result
}
