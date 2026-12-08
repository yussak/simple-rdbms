package engine_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"simple-rdbms/engine"
	"simple-rdbms/lexer"
	"simple-rdbms/parser"
	"simple-rdbms/value"
)

func TestCreateInsertSelectAfterReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	db, closeDB := openPersistentDatabase(t, path)

	executeSQL(t, db, "CREATE TABLE users (id INT, name TEXT);")
	executeSQL(t, db, "INSERT INTO users VALUES (1, 'Alice');")
	want := &engine.Result{
		Columns: []string{"id", "name"},
		Rows: [][]value.Value{{
			{Type: value.TypeInt, Int: 1},
			{Type: value.TypeText, Text: "Alice"},
		}},
	}
	assertQueryResult(t, db, "SELECT * FROM users;", want)

	if err := closeDB(); err != nil {
		t.Fatalf("DBを閉じられない: %v", err)
	}

	// 元のDBを再利用せず、同じ保存先から新しく開く。
	reopened, closeReopened := openPersistentDatabase(t, path)
	defer func() {
		if err := closeReopened(); err != nil {
			t.Errorf("再オープンしたDBを閉じられない: %v", err)
		}
	}()
	assertQueryResult(t, reopened, "SELECT * FROM users;", want)
}

func TestPersistentDatabaseMultipleRowsAndInvalidInsert(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	db, closeDB := openPersistentDatabase(t, path)
	executeSQL(t, db, "CREATE TABLE users (id INT, name TEXT);")
	executeSQL(t, db, "INSERT INTO users VALUES (1, 'Alice');")
	bad, err := parser.New(lexer.New("INSERT INTO users VALUES ('wrong', 'Bob');").Tokenize()).Parse()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engine.Execute(db, bad); err == nil {
		t.Fatal("型の異なる行を受け入れた")
	}
	executeSQL(t, db, "INSERT INTO users VALUES (2, 'Bob');")
	if err := closeDB(); err != nil {
		t.Fatal(err)
	}
	reopened, closeReopened := openPersistentDatabase(t, path)
	defer closeReopened()
	assertQueryResult(t, reopened, "SELECT name FROM users WHERE id = 2;", &engine.Result{
		Columns: []string{"name"},
		Rows:    [][]value.Value{{{Type: value.TypeText, Text: "Bob"}}},
	})
	assertQueryResult(t, reopened, "SELECT * FROM users;", &engine.Result{
		Columns: []string{"id", "name"},
		Rows: [][]value.Value{
			{{Type: value.TypeInt, Int: 1}, {Type: value.TypeText, Text: "Alice"}},
			{{Type: value.TypeInt, Int: 2}, {Type: value.TypeText, Text: "Bob"}},
		},
	})
}

func TestPersistentInsertAtRowSizeLimit(t *testing.T) {
	// 保存形式v1: ページ8192 - ヘッダー8 - 項目識別子4 - INT8 - TEXT長4。
	const maxTextBytes = 8168
	for _, tt := range []struct {
		name string
		body string
	}{
		{"ASCII", strings.Repeat("x", maxTextBytes)},
		{"日本語", strings.Repeat("あ", maxTextBytes/3) + strings.Repeat("x", maxTextBytes%3)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "db")
			db, closeDB := openPersistentDatabase(t, path)
			t.Cleanup(func() {
				if err := closeDB(); err != nil {
					t.Errorf("DBを閉じられない: %v", err)
				}
			})
			executeSQL(t, db, "CREATE TABLE notes (id INT, body TEXT);")
			executeSQL(t, db, fmt.Sprintf("INSERT INTO notes VALUES (1, '%s');", tt.body))

			// 上限ちょうどの行が1ページに収まったことを、実ファイルで確かめる。
			relationPath := filepath.Join(path, "relations", "3")
			before, err := os.ReadFile(relationPath)
			if err != nil {
				t.Fatal(err)
			}
			if len(before) != 8192 {
				t.Fatalf("上限ちょうどの行は1ページを期待した: %d バイト", len(before))
			}

			tooLarge, err := parser.New(lexer.New(fmt.Sprintf("INSERT INTO notes VALUES (2, '%sx');", tt.body)).Tokenize()).Parse()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := engine.Execute(db, tooLarge); err == nil {
				t.Fatal("上限を1バイト超える行を受け入れた")
			}
			after, err := os.ReadFile(relationPath)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(before, after) {
				t.Fatal("サイズ上限による失敗で保存済みのページが変更された")
			}

			// 失敗後もINSERTでき、満杯のページの次に新しいページが作られる。
			executeSQL(t, db, "INSERT INTO notes VALUES (3, 'next');")
			info, err := os.Stat(relationPath)
			if err != nil {
				t.Fatal(err)
			}
			if info.Size() != 2*8192 {
				t.Fatalf("次の行は2ページ目を期待した: %d バイト", info.Size())
			}
			if err := closeDB(); err != nil {
				t.Fatal(err)
			}
			// Cleanupでは、以降に開いたハンドルを閉じる。
			db, closeDB = openPersistentDatabase(t, path)
			assertQueryResult(t, db, "SELECT * FROM notes;", &engine.Result{
				Columns: []string{"id", "body"},
				Rows: [][]value.Value{
					{{Type: value.TypeInt, Int: 1}, {Type: value.TypeText, Text: tt.body}},
					{{Type: value.TypeInt, Int: 3}, {Type: value.TypeText, Text: "next"}},
				},
			})
			t.Logf("TEXT %dバイトは保存、%dバイトは拒否、次の行は2ページ目に保存し再オープン後も復元", len(tt.body), len(tt.body)+1)
		})
	}
}

func TestPersistentDatabaseAcrossPages(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	db, closeDB := openPersistentDatabase(t, path)
	executeSQL(t, db, "CREATE TABLE notes (id INT, body TEXT);")
	want := &engine.Result{Columns: []string{"id", "body"}}
	for i := 0; i < 20; i++ {
		body := strings.Repeat(string(rune('a'+i)), 1000)
		executeSQL(t, db, fmt.Sprintf("INSERT INTO notes VALUES (%d, '%s');", i, body))
		want.Rows = append(want.Rows, []value.Value{{Type: value.TypeInt, Int: int64(i)}, {Type: value.TypeText, Text: body}})
	}
	if err := closeDB(); err != nil {
		t.Fatal(err)
	}
	reopened, closeReopened := openPersistentDatabase(t, path)
	assertQueryResult(t, reopened, "SELECT * FROM notes;", want)
	executeSQL(t, reopened, "DELETE FROM notes WHERE id = 19;")
	if err := closeReopened(); err != nil {
		t.Fatal(err)
	}
	reopenedAgain, closeAgain := openPersistentDatabase(t, path)
	defer closeAgain()
	want.Rows = want.Rows[:19]
	assertQueryResult(t, reopenedAgain, "SELECT * FROM notes;", want)
}

func TestPersistentDeleteAfterReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	db, closeDB := openPersistentDatabase(t, path)
	executeSQL(t, db, "CREATE TABLE notes (id INT);")
	executeSQL(t, db, "INSERT INTO notes VALUES (1);")
	executeSQL(t, db, "INSERT INTO notes VALUES (2);")
	executeSQL(t, db, "DELETE FROM notes WHERE id = 1;")
	if err := closeDB(); err != nil {
		t.Fatal(err)
	}
	reopened, closeReopened := openPersistentDatabase(t, path)
	assertQueryResult(t, reopened, "SELECT * FROM notes;", &engine.Result{
		Columns: []string{"id"},
		Rows:    [][]value.Value{{{Type: value.TypeInt, Int: 2}}},
	})
	executeSQL(t, reopened, "DELETE FROM notes;")
	if err := closeReopened(); err != nil {
		t.Fatal(err)
	}
	reopenedAgain, closeAgain := openPersistentDatabase(t, path)
	defer closeAgain()
	assertQueryResult(t, reopenedAgain, "SELECT * FROM notes;", &engine.Result{Columns: []string{"id"}, Rows: [][]value.Value{}})
	executeSQL(t, reopenedAgain, "INSERT INTO notes VALUES (3);")
	assertQueryResult(t, reopenedAgain, "SELECT * FROM notes;", &engine.Result{
		Columns: []string{"id"},
		Rows:    [][]value.Value{{{Type: value.TypeInt, Int: 3}}},
	})
}

func TestPersistentDeleteRejectsInvalidConditionWithoutChange(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	db, closeDB := openPersistentDatabase(t, path)
	executeSQL(t, db, "CREATE TABLE notes (id INT);")
	executeSQL(t, db, "INSERT INTO notes VALUES (1);")
	for _, sql := range []string{
		"DELETE FROM notes WHERE missing = 1;",
		"DELETE FROM notes WHERE id = 'wrong';",
	} {
		node, err := parser.New(lexer.New(sql).Tokenize()).Parse()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := engine.Execute(db, node); err == nil {
			t.Fatalf("不正な条件を受け入れた: %s", sql)
		}
	}
	if err := closeDB(); err != nil {
		t.Fatal(err)
	}
	reopened, closeReopened := openPersistentDatabase(t, path)
	defer closeReopened()
	assertQueryResult(t, reopened, "SELECT * FROM notes;", &engine.Result{
		Columns: []string{"id"},
		Rows:    [][]value.Value{{{Type: value.TypeInt, Int: 1}}},
	})
}

func TestPersistentDatabaseReopensMultipleTables(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	db, closeDB := openPersistentDatabase(t, path)
	executeSQL(t, db, "CREATE TABLE users (id INT, name TEXT);")
	executeSQL(t, db, "INSERT INTO users VALUES (1, 'Alice');")
	executeSQL(t, db, "CREATE TABLE notes (body TEXT);")
	executeSQL(t, db, "INSERT INTO notes VALUES ('東京');")
	if err := closeDB(); err != nil {
		t.Fatal(err)
	}
	reopened, closeReopened := openPersistentDatabase(t, path)
	defer closeReopened()
	assertQueryResult(t, reopened, "SELECT * FROM users;", &engine.Result{
		Columns: []string{"id", "name"},
		Rows:    [][]value.Value{{{Type: value.TypeInt, Int: 1}, {Type: value.TypeText, Text: "Alice"}}},
	})
	assertQueryResult(t, reopened, "SELECT * FROM notes;", &engine.Result{
		Columns: []string{"body"},
		Rows:    [][]value.Value{{{Type: value.TypeText, Text: "東京"}}},
	})
}

func TestPersistentDatabaseRejectsDamagedRelation(t *testing.T) {
	for _, tt := range []struct {
		name      string
		damage    func([]byte) []byte
		openError bool
		wantError string
	}{
		{"途中で切れたページ", func(page []byte) []byte { return page[:len(page)-1] }, true, "ファイル形式が不正"},
		{"重複した行の位置", func(page []byte) []byte {
			// 2行目の項目識別子を1行目と同じ位置に向ける。
			binary.LittleEndian.PutUint16(page[12:14], binary.LittleEndian.Uint16(page[8:10]))
			return page
		}, false, "項目識別子"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "db")
			db, closeDB := openPersistentDatabase(t, path)
			executeSQL(t, db, "CREATE TABLE notes (id INT);")
			executeSQL(t, db, "INSERT INTO notes VALUES (1);")
			executeSQL(t, db, "INSERT INTO notes VALUES (2);")
			if err := closeDB(); err != nil {
				t.Fatal(err)
			}
			relationPath := filepath.Join(path, "relations", "3")
			page, err := os.ReadFile(relationPath)
			if err != nil {
				t.Fatal(err)
			}
			damaged := tt.damage(page)
			if err := os.WriteFile(relationPath, damaged, 0600); err != nil {
				t.Fatal(err)
			}
			reopened, err := engine.OpenDatabase(path)
			if reopened != nil {
				defer reopened.Close()
			}
			if tt.openError {
				if err == nil || !strings.Contains(err.Error(), tt.wantError) {
					t.Fatalf("再オープンで %q を期待した: %v", tt.wantError, err)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				for _, sql := range []string{"SELECT * FROM notes;", "INSERT INTO notes VALUES (3);", "DELETE FROM notes;"} {
					if err := executeExpectError(t, reopened, sql); !strings.Contains(err.Error(), tt.wantError) {
						t.Fatalf("%s で %q を期待した: %v", sql, tt.wantError, err)
					}
				}
			}
			after, err := os.ReadFile(relationPath)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(damaged, after) {
				t.Fatal("エラーになった操作がテーブルのファイルを書き換えた")
			}
		})
	}
}

func TestPersistentDatabaseReportsMissingRelation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	db, closeDB := openPersistentDatabase(t, path)
	defer closeDB()
	executeSQL(t, db, "CREATE TABLE notes (id INT);")
	executeSQL(t, db, "INSERT INTO notes VALUES (1);")
	relationPath := filepath.Join(path, "relations", "3")
	backupPath := filepath.Join(path, "notes-backup")
	if err := os.Rename(relationPath, backupPath); err != nil {
		t.Fatal(err)
	}
	for _, sql := range []string{"SELECT * FROM notes;", "INSERT INTO notes VALUES (2);", "DELETE FROM notes;"} {
		if err := executeExpectError(t, db, sql); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s でファイル不在のエラーを期待した: %v", sql, err)
		}
	}
	if _, err := os.Stat(relationPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("退避したファイルの位置が空であることを期待した: %v", err)
	}
	if err := os.Rename(backupPath, relationPath); err != nil {
		t.Fatal(err)
	}
	assertQueryResult(t, db, "SELECT * FROM notes;", &engine.Result{
		Columns: []string{"id"},
		Rows:    [][]value.Value{{{Type: value.TypeInt, Int: 1}}},
	})
}

func executeExpectError(t *testing.T, db *engine.Database, sql string) error {
	t.Helper()
	node, err := parser.New(lexer.New(sql).Tokenize()).Parse()
	if err != nil {
		t.Fatal(err)
	}
	result, err := engine.Execute(db, node)
	if err == nil || result != nil {
		t.Fatalf("%s で結果を伴わないエラーを期待した: result=%v err=%v", sql, result, err)
	}
	return err
}

func openPersistentDatabase(t *testing.T, path string) (*engine.Database, func() error) {
	t.Helper()
	db, err := engine.OpenDatabase(path)
	if err != nil {
		t.Fatalf("永続DBを開けない: %v", err)
	}
	return db, db.Close
}
